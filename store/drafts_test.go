// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"bytes"
	"errors"
	"testing"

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

// A draft already queued to be sent is not queued a second time: it goes once.
func TestASecondSendOfOneDraftIsNotQueued(t *testing.T) {
	f := newFixture(t)
	draft := f.upsert(f.archive.ID, msg{uid: 0, header: "d@example.org"})[0]
	if first := f.enqueue(model.Send(draft)); first == 0 {
		t.Fatal("the first send was not queued")
	}
	if second := f.enqueue(model.Send(draft)); second != 0 {
		t.Fatalf("a second send was queued as %d", second)
	}
	if got := actions(f.pending()); !sameActions(got, []model.Action{model.Send(draft)}) {
		t.Fatalf("queued %+v", got)
	}
}

// Deleting a draft whose send is queued takes the send back.
func TestDeletingADraftTakesBackItsQueuedSend(t *testing.T) {
	f := newFixture(t)
	draft := f.upsert(f.archive.ID, msg{uid: 0, header: "d@example.org"})[0]
	f.enqueue(model.Send(draft))
	f.enqueue(model.Delete(draft))
	if got := actions(f.pending()); !sameActions(got, []model.Action{model.Delete(draft)}) {
		t.Fatalf("queued %+v", got)
	}
}

// A draft kept is queued in the same step, with its body and protection.
func TestKeepingADraftQueuesItsChangeWithIt(t *testing.T) {
	f := newFixture(t)
	req := &model.ProtectionRequirement{Kind: model.ProtectSign, Protection: "p"}
	id, err := f.keep(Draft{Body: []byte("body"), Protection: req, Then: model.ActionSend})
	f.must(err)
	body, err := f.s.Body(ctx, id)
	f.must(err)
	got, err := f.s.Protection(ctx, id)
	f.must(err)
	if !bytes.Equal(body, []byte("body")) || got == nil || got.Kind != model.ProtectSign ||
		!sameActions(actions(f.pending()), []model.Action{model.Send(id)}) {
		t.Fatalf("body %q, protection %+v, queued %+v", body, got, actions(f.pending()))
	}
}

// A draft whose send is queued is not written again: what the owner confirmed is what goes.
func TestADraftWithAQueuedSendIsNotWrittenAgain(t *testing.T) {
	f := newFixture(t)
	id, err := f.keep(Draft{Body: []byte("confirmed"), Then: model.ActionSend})
	f.must(err)
	row, _ := f.message(id)
	row.Subject = "rewritten"
	if _, err := f.keep(Draft{Row: row, Body: []byte("rewritten"), Then: model.ActionSaveDraft}); !errors.Is(err, ErrSendPending) {
		t.Fatalf("got %v", err)
	}
	body, err := f.s.Body(ctx, id)
	f.must(err)
	if after, _ := f.message(id); !bytes.Equal(body, []byte("confirmed")) || after.Subject != "Plans" ||
		!sameActions(actions(f.pending()), []model.Action{model.Send(id)}) {
		t.Fatalf("body %q, subject %q, queued %+v", body, after.Subject, actions(f.pending()))
	}
}

// A draft written again is a message no one has had yet.
func TestWritingADraftAgainForgetsWhoTookIt(t *testing.T) {
	f := newFixture(t)
	id, err := f.keep(Draft{Body: []byte("one"), Then: model.ActionSaveDraft})
	f.must(err)
	f.must(f.s.AddSubmitted(ctx, id, []string{"bo@example.org"}))
	row, _ := f.message(id)
	_, err = f.keep(Draft{Row: row, Body: []byte("two"), Then: model.ActionSaveDraft})
	f.must(err)
	if got, _ := f.s.SubmittedTo(ctx, id); len(got) != 0 {
		t.Fatalf("taken for %v", got)
	}
}

// A keep whose queueing fails keeps nothing: no draft without its change.
func TestAKeepThatCannotQueueKeepsNothing(t *testing.T) {
	f := newFixture(t)
	before := len(f.list(ListQuery{Folder: f.archive.ID}))
	if _, err := f.keep(Draft{Body: []byte("x"), Then: model.ActionSend, Leaving: 999}); !errors.Is(err, ErrNoSuchMessage) {
		t.Fatalf("got %v", err)
	}
	if after := len(f.list(ListQuery{Folder: f.archive.ID})); after != before || len(f.pending()) != 0 {
		t.Fatalf("%d rows, %d queued", after-before, len(f.pending()))
	}
}

// A folder renumbered keeps a draft queued to be sent: the owner's writing is only here.
func TestARenumberedFolderKeepsADraftQueuedToBeSent(t *testing.T) {
	f := newFixture(t)
	queued := f.upsert(f.archive.ID, msg{uid: 3, header: "d@example.org"})[0]
	other := f.upsert(f.archive.ID, msg{uid: 4, header: "o@example.org"})[0]
	f.enqueue(model.Send(queued))
	f.must(f.s.DropFolderMessages(ctx, f.archive.ID, 99))
	kept, ok := f.message(queued)
	if _, gone := f.message(other); !ok || kept.UID != 0 || gone {
		t.Fatalf("kept %+v %v, other held %v", kept, ok, gone)
	}
}
