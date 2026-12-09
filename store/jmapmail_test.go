// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"testing"

	"github.com/outwright/outwright-engine/model"
)

// One Email in two mailboxes is a row in each folder, each under the Email's id and its blob;
// each folder numbers its own, and a row going takes its id with it.
func TestJMAPRowsArePerFolderUnderOneEmail(t *testing.T) {
	f := newFixture(t)
	f.must(f.s.SetJMAPFolder(ctx, f.inbox.ID, "m-inbox"))
	f.must(f.s.SetJMAPFolder(ctx, f.sent.ID, "m-sent"))
	row := func(folder model.FolderID, subject string) JMAPRow {
		uid, err := f.s.NextJMAPUID(ctx, folder)
		f.must(err)
		return JMAPRow{Row: model.MessageRow{UID: uid, Subject: subject, EmailID: "e1", Thread: "t-" + model.ThreadID(subject)},
			JMAPID: "e1", BlobID: "b1"}
	}
	in, err := f.s.UpsertJMAPMessages(ctx, f.inbox.ID, []JMAPRow{row(f.inbox.ID, "both")})
	f.must(err)
	sent, err := f.s.UpsertJMAPMessages(ctx, f.sent.ID, []JMAPRow{row(f.sent.ID, "both")})
	f.must(err)
	if in[0] == sent[0] {
		t.Fatal("one row for two folders")
	}
	for folder, want := range map[model.FolderID]model.MessageID{f.inbox.ID: in[0], f.sent.ID: sent[0]} {
		got, ok, err := f.s.JMAPMessage(ctx, folder, "e1")
		f.must(err)
		if !ok || got != want {
			t.Fatalf("folder %v holds %v %v, want %v", folder, got, ok, want)
		}
	}
	jmapID, blob, ok, err := f.s.JMAPIDOf(ctx, sent[0])
	f.must(err)
	if !ok || jmapID != "e1" || blob != "b1" {
		t.Fatalf("id of %q %q %v", jmapID, blob, ok)
	}
	f.must(f.s.SetJMAPState(ctx, f.inbox.ID, "7"))
	if _, state, _, _ := f.s.JMAPFolder(ctx, f.inbox.ID); state != "7" {
		t.Fatalf("state %q", state)
	}
	// Another Mailbox at the folder starts it over.
	f.must(f.s.SetJMAPFolder(ctx, f.inbox.ID, "m-other"))
	if _, state, _, _ := f.s.JMAPFolder(ctx, f.inbox.ID); state != "" {
		t.Fatalf("state kept across mailboxes: %q", state)
	}
	f.must(f.s.RemoveMessage(ctx, in[0]))
	if _, ok, _ := f.s.JMAPMessage(ctx, f.inbox.ID, "e1"); ok {
		t.Fatal("a removed row's id stayed")
	}
	held, err := f.s.JMAPHeldPage(ctx, f.sent.ID, "", 10)
	f.must(err)
	if held["e1"] != sent[0] || len(held) != 1 {
		t.Fatalf("held %v", held)
	}
}
