// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"errors"
	"reflect"
	"slices"
	"testing"

	"github.com/outwright/outwright-engine/model"
)

func actions(p []PendingAction) []model.Action {
	var out []model.Action
	for _, a := range p {
		out = append(out, a.Action)
	}
	return out
}

func TestAMoveUpdatesTheListAndQueues(t *testing.T) {
	f := newFixture(t)
	id := f.upsert(f.inbox.ID, msg{uid: 1})[0]
	f.enqueue(model.Move(id, model.FolderArchive))
	if len(f.list(allInboxes)) != 0 {
		t.Fatal("the moved message is still in the Inbox")
	}
	f.enqueue(model.SetRead(id, true))
	f.enqueue(model.Delete(id))
	p := f.pending()
	want := []model.Action{model.Move(id, model.FolderArchive), model.SetRead(id, true), model.Delete(id)}
	if !sameActions(actions(p), want) {
		t.Fatalf("got %+v", actions(p))
	}
	if trash := f.list(ListQuery{Folder: f.trash.ID}); len(trash) != 1 || !trash[0].IsRead {
		t.Fatalf("got %+v", trash)
	}
	f.must(f.s.Complete(ctx, p[0].ID))
	if len(f.pending()) != 2 {
		t.Fatal("a completed change is still pending")
	}
}

func TestAQueuedMoveCarriesItsSourceFolderAndUID(t *testing.T) {
	f := newFixture(t)
	id := f.upsert(f.inbox.ID, msg{uid: 42})[0]
	f.enqueue(model.Move(id, model.FolderArchive))
	q := f.pending()[0]
	if !reflect.DeepEqual(q.Action, model.Move(id, model.FolderArchive)) || q.SourceFolder != f.inbox.ID || q.SourceUID != 42 || q.Account != f.account.ID {
		t.Fatalf("got %+v", q)
	}
	if m, _ := f.message(id); m.UID != 0 {
		t.Fatalf("uid %d", m.UID)
	}
	// The same folder again: nothing happens, nothing is queued, the uid stays.
	other := f.upsert(f.inbox.ID, msg{uid: 43})[0]
	if got := f.enqueue(model.Move(other, model.FolderInbox)); got != 0 {
		t.Fatalf("queued %d", got)
	}
	if len(f.pending()) != 1 {
		t.Fatal("a move to where it is was queued")
	}
	if m, _ := f.message(other); m.UID != 43 {
		t.Fatalf("uid %d", m.UID)
	}
}

func TestAPermanentDeleteKeepsItsTombstone(t *testing.T) {
	f := newFixture(t)
	id := f.upsert(f.trash.ID, msg{uid: 9})[0]
	f.enqueue(model.Delete(id))
	if _, ok := f.message(id); ok {
		t.Fatal("the message is still there")
	}
	q := f.pending()[0]
	if !reflect.DeepEqual(q.Action, model.Delete(id)) || q.SourceFolder != f.trash.ID || q.SourceUID != 9 {
		t.Fatalf("got %+v", q)
	}
}

func TestEnqueueRefusesWhatCannotBeDone(t *testing.T) {
	f := newFixture(t)
	id := f.upsert(f.inbox.ID, msg{uid: 1})[0]
	other := f.addAccount("Work", "anna@work.example", 1)
	for _, c := range []struct {
		a    model.Action
		want error
	}{
		{model.SetRead(999, true), ErrNoSuchMessage},
		{model.Move(id, model.FolderJunk), ErrNoSuchFolder},
		{model.MoveTo(id, f.folderOf(other.ID, model.FolderInbox).ID), ErrNoSuchFolder},
		{model.Action{Kind: "explode", Message: id}, model.ErrInvalidAction},
	} {
		if _, err := f.s.Enqueue(ctx, c.a); !errors.Is(err, c.want) {
			t.Errorf("%+v: got %v", c.a, err)
		}
	}
	if len(f.pending()) != 0 {
		t.Fatal("a refused change was queued")
	}
}

// TestEnqueueAllIsOneChange: a batch (Mark all read) is made and queued whole, or not at all.
func TestEnqueueAllIsOneChange(t *testing.T) {
	f := newFixture(t)
	got := f.upsert(f.inbox.ID, msg{uid: 1}, msg{uid: 2})
	if _, err := f.s.EnqueueAll(ctx, []model.Action{model.SetRead(got[0], true), model.SetRead(999, true)}); !errors.Is(err, ErrNoSuchMessage) {
		t.Fatalf("got %v", err)
	}
	if m, _ := f.message(got[0]); m.IsRead || len(f.pending()) != 0 {
		t.Fatal("half a batch was kept")
	}
	queued, err := f.s.EnqueueAll(ctx, []model.Action{model.SetRead(got[0], true), model.SetRead(got[1], true)})
	f.must(err)
	if len(queued) != 2 || len(f.pending()) != 2 {
		t.Fatalf("got %v", queued)
	}
}

// TestABatchGoesOnPastAChangeWithNothingToDo: a no-op in the middle of a batch is skipped, and
// the changes after it are still made and queued.
func TestABatchGoesOnPastAChangeWithNothingToDo(t *testing.T) {
	f := newFixture(t)
	got := f.upsert(f.inbox.ID, msg{uid: 1}, msg{uid: 2})
	queued, err := f.s.EnqueueAll(ctx, []model.Action{model.Move(got[0], model.FolderInbox), model.SetRead(got[1], true)})
	f.must(err)
	if len(queued) != 2 || queued[0] != 0 || queued[1] == 0 {
		t.Fatalf("got %v", queued)
	}
	if p := f.pending(); !sameActions(actions(p), []model.Action{model.SetRead(got[1], true)}) {
		t.Fatalf("got %+v", actions(p))
	}
	if m, _ := f.message(got[1]); !m.IsRead {
		t.Fatal("the change after the no-op was not made")
	}
}

func TestSendingAgainClearsARefusal(t *testing.T) {
	f := newFixture(t)
	draft := f.upsert(f.sent.ID, msg{uid: 0, header: "<d@example.org>"})[0]
	send := f.enqueue(model.Send(draft))
	f.must(f.s.RefuseSend(ctx, send, draft, model.RecipientRefused))
	if m, _ := f.message(draft); m.NotSent != model.RecipientRefused {
		t.Fatalf("got %q", m.NotSent)
	}
	if len(f.pending()) != 0 {
		t.Fatal("a refused send is still queued")
	}
	f.enqueue(model.Send(draft))
	if m, _ := f.message(draft); m.NotSent != "" {
		t.Fatalf("got %q", m.NotSent)
	}
}

func TestSettleMoveSetsTheUIDOrDropsThePlaceholder(t *testing.T) {
	f := newFixture(t)
	got := f.upsert(f.inbox.ID, msg{uid: 1}, msg{uid: 2})
	for _, id := range got {
		f.enqueue(model.Move(id, model.FolderArchive))
	}
	f.must(f.s.SettleMove(ctx, got[0], 77))
	f.must(f.s.SettleMove(ctx, got[1], 0))
	if m, _ := f.message(got[0]); m.UID != 77 {
		t.Fatalf("uid %d", m.UID)
	}
	if _, ok := f.message(got[1]); ok {
		t.Fatal("the placeholder stayed")
	}
	if !slices.Equal(ids(f.search("preview")), []model.MessageID{got[0]}) {
		t.Fatal("the index is wrong")
	}
}

// TestAssigningAUIDAlreadyStoredKeepsThePlaceholder: the placeholder is what queued changes and
// its fetched body point at; the copy a sync stored meanwhile goes.
func TestAssigningAUIDAlreadyStoredKeepsThePlaceholder(t *testing.T) {
	f := newFixture(t)
	placeholder := f.upsert(f.inbox.ID, msg{uid: 3})[0]
	_, err := f.s.db.Exec(`UPDATE message SET uid = 0, body = ?, is_flagged = 1 WHERE id = ?`, []byte("kept"), placeholder)
	f.must(err)
	f.upsert(f.inbox.ID, msg{uid: 7})
	f.must(f.s.SettleMove(ctx, placeholder, 7))
	if idx := f.folderIndex(f.inbox.ID); len(idx) != 1 || idx[7] != placeholder {
		t.Fatalf("got %v", idx)
	}
	body, err := f.s.Body(ctx, placeholder)
	if err != nil || string(body) != "kept" {
		t.Fatalf("body %q %v", body, err)
	}
	if m, _ := f.message(placeholder); !m.IsFlagged {
		t.Fatal("the placeholder lost its flag")
	}
	f.upsert(f.inbox.ID, msg{uid: 9})
	f.must(f.s.SetUID(ctx, placeholder, 9))
	if idx := f.folderIndex(f.inbox.ID); len(idx) != 1 || idx[9] != placeholder {
		t.Fatalf("got %v", idx)
	}
}

func TestASecondRowForTheSameUIDIsRefused(t *testing.T) {
	f := newFixture(t)
	f.upsert(f.inbox.ID, msg{uid: 7})
	_, err := f.s.db.Exec(`INSERT INTO message (account, folder, uid, thread, from_name, from_email, from_key, to_json,
		cc_json, people_key, subject, preview, date, is_read, is_flagged, has_attachment, is_invitation, inbox_class)
		SELECT account, folder, uid, thread, from_name, from_email, from_key, to_json, cc_json, people_key, subject,
		preview, date, is_read, is_flagged, has_attachment, is_invitation, inbox_class FROM message WHERE uid = 7`)
	if err == nil {
		t.Fatal("a second row for the uid was stored")
	}
}

func TestPlaceholdersMayRepeat(t *testing.T) {
	f := newFixture(t)
	f.upsert(f.inbox.ID, msg{uid: 1}, msg{uid: 2})
	if _, err := f.s.db.Exec(`UPDATE message SET uid = 0`); err != nil {
		t.Fatal(err)
	}
}

func TestForgettingAQueuedUIDLeavesTheActionToBeFound(t *testing.T) {
	f := newFixture(t)
	id := f.upsert(f.inbox.ID, msg{uid: 42})[0]
	f.enqueue(model.SetFlagged(id, true))
	f.must(f.s.ForgetSourceUID(ctx, f.pending()[0].ID))
	after := f.pending()[0]
	if after.SourceUID != 0 || after.SourceFolder != f.inbox.ID || !reflect.DeepEqual(after.Action, model.SetFlagged(id, true)) {
		t.Fatalf("got %+v", after)
	}
}

func TestMovedAwayUIDsAreTheOnesStillQueued(t *testing.T) {
	f := newFixture(t)
	got := f.upsert(f.inbox.ID, msg{uid: 1}, msg{uid: 2})
	f.enqueue(model.Move(got[0], model.FolderArchive))
	away, err := f.s.MovedAwayUIDs(ctx, f.inbox.ID)
	f.must(err)
	if len(away) != 1 || !away[1] {
		t.Fatalf("got %v", away)
	}
}

// TestSettleSendFilesTheCopyAsItsOwnStep: the send is done at once and the copy is filed by a
// fileSent queued in its place, with where the draft stood.
func TestSettleSendFilesTheCopyAsItsOwnStep(t *testing.T) {
	f := newFixture(t)
	drafts := f.folderOf(f.account.ID, model.FolderArchive) // stands in for Drafts
	draft := f.upsert(drafts.ID, msg{uid: 5, header: "<d@example.org>"})[0]
	send := f.enqueue(model.Send(draft))
	at := minutes(30)
	filed, err := f.s.SettleSend(ctx, send, draft, []byte("the copy"), at, false)
	f.must(err)
	p := f.pending()
	if len(p) != 1 || p[0].ID != filed || !reflect.DeepEqual(p[0].Action, model.FileSent(draft)) || p[0].SourceFolder != drafts.ID || p[0].SourceUID != 5 {
		t.Fatalf("got %+v", p)
	}
	m, _ := f.message(draft)
	if m.Folder != f.sent.ID || m.UID != 0 || !m.IsRead || !m.Date.Equal(at) || !m.HasBody {
		t.Fatalf("got %+v", m)
	}
}

func TestSettleSendWithoutASentFolderRemovesTheDraft(t *testing.T) {
	f := newFixture(t)
	f.must(f.s.ReplaceFolders(ctx, f.account.ID, []model.Folder{{Path: "INBOX", Name: "INBOX", Kind: model.FolderInbox}}))
	draft := f.upsert(f.inbox.ID, msg{uid: 0, header: "<d@example.org>"})[0]
	send := f.enqueue(model.Send(draft))
	filed, err := f.s.SettleSend(ctx, send, draft, []byte("copy"), minutes(1), false)
	f.must(err)
	if _, ok := f.message(draft); ok || filed != 0 || len(f.pending()) != 0 {
		t.Fatalf("filed %d", filed)
	}
}

func TestTheSubmittedAddressesAreKept(t *testing.T) {
	f := newFixture(t)
	draft := f.upsert(f.sent.ID, msg{uid: 0, header: "<d@example.org>"})[0]
	f.must(f.s.AddSubmitted(ctx, draft, []string{"Bo@Example.org"}))
	f.must(f.s.AddSubmitted(ctx, draft, []string{"cy@example.org", "bo@example.org"}))
	got, err := f.s.SubmittedTo(ctx, draft)
	f.must(err)
	if len(got) != 2 || !got["bo@example.org"] || !got["cy@example.org"] {
		t.Fatalf("got %v", got)
	}
	if err := f.s.AddSubmitted(ctx, 999, []string{"x@example.org"}); !errors.Is(err, ErrNoSuchMessage) {
		t.Fatalf("got %v", err)
	}
}

// A failure is counted and its change stays queued, tried again next run (ActionRunner.run).
func TestAFailureIsCountedAndTheChangeStaysQueued(t *testing.T) {
	f := newFixture(t)
	got := f.upsert(f.inbox.ID, msg{uid: 1}, msg{uid: 2})
	first := f.enqueue(model.SetRead(got[0], true))
	f.enqueue(model.SetRead(got[1], true))
	n, err := f.s.Fail(ctx, first, "network")
	f.must(err)
	if n != 1 {
		t.Fatalf("attempts %d", n)
	}
	if n, _ = f.s.Fail(ctx, first, "imap.bad"); n != 2 {
		t.Fatalf("attempts %d", n)
	}
	p := f.pending()
	if len(p) != 2 || p[0].Attempts != 2 || p[0].Code != "imap.bad" {
		t.Fatalf("got %+v", p)
	}
	if n, err := f.s.PendingCount(ctx, f.account.ID); err != nil || n != 2 {
		t.Fatalf("count %d, %v", n, err)
	}
	if _, err := f.s.Fail(ctx, 999, "x"); !errors.Is(err, ErrNoSuchAction) {
		t.Fatalf("got %v", err)
	}
}

// TestABrokenQueuedChangeIsRemoved: a stored change that cannot be read never stops the queue.
func TestABrokenQueuedChangeIsRemoved(t *testing.T) {
	f := newFixture(t)
	id := f.upsert(f.inbox.ID, msg{uid: 1})[0]
	broken := f.enqueue(model.SetRead(id, true))
	f.enqueue(model.SetFlagged(id, true))
	_, err := f.s.db.Exec(`UPDATE pending_action SET action = '{"kind":"explode"}' WHERE id = ?`, broken)
	f.must(err)
	if p := f.pending(); len(p) != 1 || !reflect.DeepEqual(p[0].Action, model.SetFlagged(id, true)) {
		t.Fatalf("got %+v", p)
	}
	var left int
	f.must(f.s.db.QueryRow(`SELECT COUNT(*) FROM pending_action`).Scan(&left))
	if left != 1 {
		t.Fatalf("%d left", left)
	}
}

func TestTheQueueKeepsItsOrderAcrossAReopen(t *testing.T) {
	f := newFixture(t)
	got := f.upsert(f.inbox.ID, msg{uid: 1}, msg{uid: 2}, msg{uid: 3})
	want := []model.Action{model.SetFlagged(got[2], true), model.SetRead(got[0], true), model.Move(got[1], model.FolderArchive), model.SetRead(got[2], true)}
	for _, a := range want {
		f.enqueue(a)
	}
	f.must(f.s.Close())
	f.s = open(t, f.path)
	if !sameActions(actions(f.pending()), want) {
		t.Fatalf("got %+v", actions(f.pending()))
	}
}

func TestPendingIsBounded(t *testing.T) {
	f := newFixture(t)
	id := f.upsert(f.inbox.ID, msg{uid: 1})[0]
	for i := range 5 {
		f.enqueue(model.SetRead(id, i%2 == 0))
	}
	p, err := f.s.Pending(ctx, f.account.ID, 2)
	f.must(err)
	if len(p) != 2 {
		t.Fatalf("got %d", len(p))
	}
}

func TestMarkProtectedKeepsTheRowAsWritten(t *testing.T) {
	f := newFixture(t)
	id := f.upsert(f.sent.ID, msg{uid: 0, subject: "Lön", header: "<d@example.org>"})[0]
	f.must(f.s.MarkProtected(ctx, id))
	f.must(f.s.SetUID(ctx, id, 4))
	f.upsert(f.sent.ID, msg{uid: 4, subject: "...", header: "<d@example.org>"})
	if m, _ := f.message(id); m.Subject != "Lön" || !m.IsProtected || !m.IsDecrypted {
		t.Fatalf("got %+v", m)
	}
}

// sameActions is whether two lists hold the same actions in order (an action holds a slice, so it
// isn't comparable).
func sameActions(a, b []model.Action) bool {
	return slices.EqualFunc(a, b, func(x, y model.Action) bool { return reflect.DeepEqual(x, y) })
}
