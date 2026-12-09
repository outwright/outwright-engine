// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"slices"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/model"
)

// graphFolders gives the fixture's Inbox and Sent their Graph ids.
func (f *fixture) graphFolders() {
	f.t.Helper()
	f.must(f.s.SetGraphFolder(ctx, f.inbox.ID, "g-inbox", ""))
	f.must(f.s.SetGraphFolder(ctx, f.sent.ID, "g-sent", ""))
}

// graphMessage stores a Graph message in the folder under the next engine uid, mapped to its
// Graph id and conversation.
func (f *fixture) graphMessage(folder model.FolderID, graphID, conversation string, m msg) model.MessageID {
	f.t.Helper()
	uid, err := f.s.NextGraphUID(ctx, folder)
	f.must(err)
	m.uid = uid
	id := f.upsert(folder, m)[0]
	f.must(f.s.SetGraphMessage(ctx, id, folder, graphID, conversation))
	return id
}

func TestGraphUIDsAreStableAndPerFolder(t *testing.T) {
	f := newFixture(t)
	f.graphFolders()
	a := f.graphMessage(f.inbox.ID, "AAA", "c1", msg{subject: "first"})
	b := f.graphMessage(f.inbox.ID, "BBB", "c1", msg{subject: "second"})
	s := f.graphMessage(f.sent.ID, "SSS", "c2", msg{subject: "sent"})
	ra, _ := f.message(a)
	rb, _ := f.message(b)
	rs, _ := f.message(s)
	if ra.UID == 0 || rb.UID == 0 || ra.UID == rb.UID {
		t.Fatalf("inbox uids %d, %d", ra.UID, rb.UID)
	}
	if rs.UID != ra.UID {
		t.Errorf("each folder numbers from its own start: sent %d, inbox's first %d", rs.UID, ra.UID)
	}
	// The same Graph id answers the same message, sync after sync.
	for range 2 {
		got, ok, err := f.s.GraphMessage(ctx, f.inbox.ID, "BBB")
		f.must(err)
		if !ok || got != b {
			t.Fatalf("BBB is %v %v, want %v", got, ok, b)
		}
	}
	if _, ok, err := f.s.GraphMessage(ctx, f.sent.ID, "BBB"); err != nil || ok {
		t.Errorf("BBB found in Sent: %v %v", ok, err)
	}
	// A uid let go of is never given again.
	f.must(f.s.RemoveMessage(ctx, b))
	next, err := f.s.NextGraphUID(ctx, f.inbox.ID)
	f.must(err)
	if next == ra.UID || next == rb.UID {
		t.Errorf("uid %d given again", next)
	}
	// A folder with no Graph id has no Graph numbering.
	if _, err := f.s.NextGraphUID(ctx, f.trash.ID); err == nil {
		t.Error("a folder with no Graph id was numbered")
	}
	// A folder's Graph id and its delta link are kept.
	f.must(f.s.SetGraphFolder(ctx, f.inbox.ID, "g-inbox", "https://graph.example.org/delta?token=1"))
	id, link, ok, err := f.s.GraphFolder(ctx, f.inbox.ID)
	f.must(err)
	if !ok || id != "g-inbox" || link != "https://graph.example.org/delta?token=1" {
		t.Errorf("graph folder %q %q %v", id, link, ok)
	}
	// Numbering goes on after the link changed.
	after, err := f.s.NextGraphUID(ctx, f.inbox.ID)
	f.must(err)
	if after <= next {
		t.Errorf("uid %d after %d", after, next)
	}
}

func TestGraphMappingGoesWithTheMessage(t *testing.T) {
	f := newFixture(t)
	f.graphFolders()
	id := f.graphMessage(f.inbox.ID, "AAA", "c1", msg{})
	if got, ok, err := f.s.GraphIDOf(ctx, id); err != nil || !ok || got != "AAA" {
		t.Fatalf("graph id %q %v %v", got, ok, err)
	}
	// A move: the mapping follows it to the other folder.
	f.must(f.s.SetGraphMessage(ctx, id, f.sent.ID, "AAA", "c1"))
	if _, ok, _ := f.s.GraphMessage(ctx, f.inbox.ID, "AAA"); ok {
		t.Error("still mapped in the Inbox after the move")
	}
	if got, ok, _ := f.s.GraphMessage(ctx, f.sent.ID, "AAA"); !ok || got != id {
		t.Errorf("mapped in Sent: %v %v", got, ok)
	}
	f.must(f.s.RemoveMessage(ctx, id))
	if _, ok, err := f.s.GraphIDOf(ctx, id); err != nil || ok {
		t.Errorf("the mapping outlived its message: %v %v", ok, err)
	}
	if _, ok, err := f.s.GraphMessage(ctx, f.sent.ID, "AAA"); err != nil || ok {
		t.Errorf("the Graph id still answers: %v %v", ok, err)
	}
	// A folder gone takes its Graph id with it.
	others := slices.DeleteFunc(f.folders(f.account.ID), func(x model.Folder) bool { return x.ID == f.inbox.ID })
	f.must(f.s.ReplaceFolders(ctx, f.account.ID, others))
	if _, _, ok, err := f.s.GraphFolder(ctx, f.inbox.ID); err != nil || ok {
		t.Errorf("a removed folder's Graph id stayed: %v %v", ok, err)
	}
}

func TestThreadOfConversation(t *testing.T) {
	f := newFixture(t)
	f.graphFolders()
	f.graphMessage(f.inbox.ID, "AAA", "conv-1", msg{thread: "thread-a"})
	f.graphMessage(f.inbox.ID, "BBB", "conv-2", msg{thread: "thread-b"})
	got, ok, err := f.s.ThreadOfConversation(ctx, f.account.ID, "conv-1")
	f.must(err)
	if !ok || got != "thread-a" {
		t.Errorf("conv-1 is %q %v", got, ok)
	}
	if _, ok, err := f.s.ThreadOfConversation(ctx, f.account.ID, "conv-9"); err != nil || ok {
		t.Errorf("an unknown conversation answered: %v %v", ok, err)
	}
	other := f.addAccount("Bo", "bo@example.org", 1)
	if _, ok, err := f.s.ThreadOfConversation(ctx, other.ID, "conv-1"); err != nil || ok {
		t.Errorf("another account's conversation answered: %v %v", ok, err)
	}
}

func TestDropQueuedChangesKeepsSends(t *testing.T) {
	f := newFixture(t)
	read, draft := f.upsert(f.inbox.ID, msg{uid: 1}, msg{uid: 2})[0], f.upsert(f.inbox.ID, msg{uid: 3})[0]
	f.enqueue(model.SetRead(read, true))
	f.enqueue(model.Send(draft))
	f.enqueue(model.SetFlagged(read, true))
	other := f.addAccount("Bo", "bo@example.org", 1)
	theirs := f.upsert(f.folderOf(other.ID, model.FolderInbox).ID, msg{uid: 1})[0]
	f.enqueue(model.SetRead(theirs, true))
	f.must(f.s.DropQueuedChanges(ctx, f.account.ID))
	left := f.pending()
	if len(left) != 1 || left[0].Action.Kind != model.ActionSend || left[0].Action.Message != draft {
		t.Errorf("left %+v, want the send alone", left)
	}
	if p, err := f.s.Pending(ctx, other.ID, 10); err != nil || len(p) != 1 {
		t.Errorf("another account's queue: %d %v", len(p), err)
	}
}

// A folder that gives way to another holding its path takes its messages' Graph ids along.
func TestAdoptFolderCarriesTheGraphIDs(t *testing.T) {
	f := newFixture(t)
	f.graphFolders()
	f.must(f.s.SetGraphFolder(ctx, f.archive.ID, "g-archive", ""))
	moved := f.graphMessage(f.archive.ID, "AAA", "c1", msg{subject: "archived"})
	f.must(f.s.AdoptFolder(ctx, f.archive.ID, f.inbox.Path))
	got, ok, err := f.s.GraphMessage(ctx, f.inbox.ID, "AAA")
	f.must(err)
	if !ok || got != moved {
		t.Fatalf("AAA is %v %v in the Inbox, want %v", got, ok, moved)
	}
}

// A folder giving way to another that takes its path hands it what the server never numbered,
// with its Graph ids, and the drafts a send or a save waits on; only its other numbered mail goes,
// and is told.
func TestARetiredFolderKeepsWhatWaitsWithItsGraphIDs(t *testing.T) {
	f := newFixture(t)
	f.graphFolders()
	f.must(f.s.SetGraphFolder(ctx, f.archive.ID, "g-archive", ""))
	f.must(f.s.SetGraphFolder(ctx, f.trash.ID, "g-trash", ""))
	gone := f.graphMessage(f.archive.ID, "OLD", "c1", msg{subject: "numbered"})
	draft := f.graphMessage(f.archive.ID, "DRAFT", "c2", msg{subject: "draft", header: "d1@example.org"})
	f.enqueue(model.Send(draft))
	moved := f.graphMessage(f.archive.ID, "MOVED", "c3", msg{subject: "moved here"})
	f.must(f.s.SetUID(ctx, moved, 0))
	retired, err := f.s.RepathFolders(ctx, f.account.ID, map[model.FolderID]string{f.trash.ID: f.archive.Path}, "/")
	f.must(err)
	for graphID, id := range map[string]model.MessageID{"MOVED": moved, "DRAFT": draft} {
		got, ok, err := f.s.GraphMessage(ctx, f.trash.ID, graphID)
		f.must(err)
		if !ok || got != id {
			t.Errorf("%s is %v %v in the folder taking the path, want %v", graphID, got, ok, id)
		}
	}
	if _, held := f.message(gone); held {
		t.Error("the numbered message stayed")
	}
	if len(retired) != 1 || retired[0].Folder != f.archive.ID || retired[0].To != f.trash.ID ||
		!slices.Equal(retired[0].Removed, []model.MessageID{gone}) {
		t.Fatalf("retired %+v", retired)
	}
	if got := slices.Sorted(slices.Values(retired[0].Moved)); !slices.Equal(got, slices.Sorted(slices.Values([]model.MessageID{draft, moved}))) {
		t.Errorf("moved %v", got)
	}
}

// A draft a save waits on, in a folder giving way to another that holds the same Graph message,
// is one message there: the owner's queued draft, with the Graph id; the other row goes, and is
// told.
func TestARetiredFolderKeepsTheQueuedDraftOverTheSameGraphMessage(t *testing.T) {
	f := newFixture(t)
	f.graphFolders()
	f.must(f.s.SetGraphFolder(ctx, f.archive.ID, "g-archive", ""))
	f.must(f.s.SetGraphFolder(ctx, f.trash.ID, "g-trash", ""))
	draft := f.graphMessage(f.archive.ID, "DRAFT", "c1", msg{subject: "as the owner wrote it", header: "d1@example.org"})
	f.enqueue(model.SaveDraft(draft))
	server := f.graphMessage(f.trash.ID, "DRAFT", "c1", msg{subject: "as Graph had it", header: "d1@example.org"})
	retired, err := f.s.RepathFolders(ctx, f.account.ID, map[model.FolderID]string{f.trash.ID: f.archive.Path}, "/")
	f.must(err)
	got, ok, err := f.s.GraphMessage(ctx, f.trash.ID, "DRAFT")
	f.must(err)
	if !ok || got != draft {
		t.Errorf("DRAFT is %v %v in the folder taking the path, want %v", got, ok, draft)
	}
	var n int
	f.must(f.s.db.QueryRow(`SELECT COUNT(*) FROM message WHERE folder = ? AND message_id_header = ?`,
		int64(f.trash.ID), "d1@example.org").Scan(&n))
	if n != 1 {
		t.Errorf("%d rows of the draft", n)
	}
	if r, held := f.message(draft); !held || r.Subject != "as the owner wrote it" {
		t.Errorf("the queued draft is %+v, held %v", r, held)
	}
	if len(retired) != 1 || !slices.Equal(retired[0].Replaced, []model.MessageID{server}) {
		t.Errorf("retired %+v", retired)
	}
}

// A send queued on the row of the folder taking the path, given way to the retired folder's row of
// the same Graph message, is queued on the row that stays: never lost.
func TestARetiredFolderKeepsASendQueuedOnTheRowThatGivesWay(t *testing.T) {
	f := newFixture(t)
	f.graphFolders()
	f.must(f.s.SetGraphFolder(ctx, f.archive.ID, "g-archive", ""))
	f.must(f.s.SetGraphFolder(ctx, f.trash.ID, "g-trash", ""))
	draft := f.graphMessage(f.archive.ID, "DRAFT", "c1", msg{subject: "as the owner wrote it", header: "d1@example.org"})
	f.enqueue(model.SaveDraft(draft))
	server := f.graphMessage(f.trash.ID, "DRAFT", "c1", msg{subject: "as Graph had it", header: "d1@example.org"})
	f.enqueue(model.Send(server))
	_, err := f.s.RepathFolders(ctx, f.account.ID, map[model.FolderID]string{f.trash.ID: f.archive.Path}, "/")
	f.must(err)
	want := []model.Action{model.SaveDraft(draft), model.Send(draft)}
	if got := actions(f.pending()); !sameActions(got, want) {
		t.Errorf("queued %+v, want %+v", got, want)
	}
}

// A send queued on both rows of one Graph message, one giving way to the other, is queued once.
func TestARetiredFolderQueuesASendOnBothRowsOnce(t *testing.T) {
	f := newFixture(t)
	f.graphFolders()
	f.must(f.s.SetGraphFolder(ctx, f.archive.ID, "g-archive", ""))
	f.must(f.s.SetGraphFolder(ctx, f.trash.ID, "g-trash", ""))
	draft := f.graphMessage(f.archive.ID, "DRAFT", "c1", msg{subject: "as the owner wrote it", header: "d1@example.org"})
	f.enqueue(model.Send(draft))
	server := f.graphMessage(f.trash.ID, "DRAFT", "c1", msg{subject: "as Graph had it", header: "d1@example.org"})
	f.enqueue(model.Send(server))
	_, err := f.s.RepathFolders(ctx, f.account.ID, map[model.FolderID]string{f.trash.ID: f.archive.Path}, "/")
	f.must(err)
	want := []model.Action{model.Send(draft)}
	if got := actions(f.pending()); !sameActions(got, want) {
		t.Errorf("queued %+v, want %+v", got, want)
	}
}

// A send whose answer was lost, on the row that gives way, is the one queued when the row that
// stays holds a later send of the same Graph message: what was tried keeps its guard against a
// second send.
func TestARetiredFolderKeepsTheSendWhoseAnswerWasLost(t *testing.T) {
	f := newFixture(t)
	f.graphFolders()
	f.must(f.s.SetGraphFolder(ctx, f.archive.ID, "g-archive", ""))
	f.must(f.s.SetGraphFolder(ctx, f.trash.ID, "g-trash", ""))
	server := f.graphMessage(f.trash.ID, "DRAFT", "c1", msg{subject: "as Graph had it", header: "d1@example.org"})
	tried := f.enqueue(model.Send(server))
	f.must(f.s.NoteKeptDrafts(ctx, tried, []string{}))
	f.must(f.s.NoteAnswerLost(ctx, tried, time.Unix(1_800_000_000, 0), "", true))
	draft := f.graphMessage(f.archive.ID, "OTHER", "c1", msg{subject: "as the owner wrote it", header: "d1@example.org"})
	f.enqueue(model.Send(draft))
	_, err := f.s.db.Exec(`UPDATE graph_message SET graph_id = 'DRAFT' WHERE message = ?`, int64(draft))
	f.must(err)
	_, err = f.s.RepathFolders(ctx, f.account.ID, map[model.FolderID]string{f.trash.ID: f.archive.Path}, "/")
	f.must(err)
	p := f.pending()
	if len(p) != 1 || p[0].ID != tried || !sameActions(actions(p), []model.Action{model.Send(draft)}) || !p[0].LostMailSend || p[0].LostSince.IsZero() {
		t.Errorf("queued %+v, want the tried send %d on %d", p, tried, draft)
	}
}

// A send for a row whose Graph message another row has queued to be sent is not queued again.
func TestASendOfAGraphMessageQueuedOnAnotherRowIsNotQueuedAgain(t *testing.T) {
	f := newFixture(t)
	f.graphFolders()
	f.must(f.s.SetGraphFolder(ctx, f.archive.ID, "g-archive", ""))
	f.must(f.s.SetGraphFolder(ctx, f.trash.ID, "g-trash", ""))
	one := f.graphMessage(f.trash.ID, "DRAFT", "c1", msg{subject: "one", header: "d1@example.org"})
	other := f.graphMessage(f.archive.ID, "DRAFT", "c1", msg{subject: "other", header: "d1@example.org"})
	f.enqueue(model.Send(one))
	if id := f.enqueue(model.Send(other)); id != 0 {
		t.Errorf("queued again as %d", id)
	}
	if got, want := actions(f.pending()), []model.Action{model.Send(one)}; !sameActions(got, want) {
		t.Errorf("queued %+v, want %+v", got, want)
	}
}

// The messages a folder holds more than once under one Message-ID are its Graph twins, each with
// its Graph id; a Message-ID held once, or only in another folder, is none.
func TestGraphTwinsAreMessagesHeldTwiceUnderOneMessageID(t *testing.T) {
	f := newFixture(t)
	f.graphFolders()
	a := f.graphMessage(f.inbox.ID, "IMM-1", "c1", msg{subject: "a", header: "one@example.org"})
	b := f.graphMessage(f.inbox.ID, "REG-1", "c1", msg{subject: "a", header: "one@example.org"})
	f.graphMessage(f.inbox.ID, "IMM-2", "c2", msg{subject: "b", header: "two@example.org"})
	f.graphMessage(f.sent.ID, "IMM-3", "c2", msg{subject: "b", header: "two@example.org"})
	f.graphMessage(f.inbox.ID, "IMM-4", "c3", msg{subject: "c"})
	f.graphMessage(f.inbox.ID, "IMM-5", "c4", msg{subject: "d"})
	twins, err := f.s.GraphTwins(ctx, f.inbox.ID, 50)
	f.must(err)
	got := map[model.MessageID]string{}
	for _, tw := range twins {
		got[tw.Message] = tw.GraphID
	}
	if len(got) != 2 || got[a] != "IMM-1" || got[b] != "REG-1" {
		t.Errorf("twins %v", got)
	}
}
