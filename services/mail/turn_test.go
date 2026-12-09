// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
)

// The owner's changes reach the server without waiting behind the background's work: the queue
// takes the account's turn before the background work waiting for it, and a sync holding the turn
// hands it over at its next pause.

func flaggedOnServer(h *harness, uid uint32) bool {
	for _, m := range h.imap.Messages("INBOX") {
		if m.UID == uid {
			return slices.Contains(m.Flags, `\Flagged`)
		}
	}
	return false
}

// A queued change goes before the background's work that waits for the turn, whoever asked first.
func TestAQueuedChangeGoesBeforeTheBackgroundsWaitingWork(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(mail("One"), "INBOX")
	s := h.synced()
	row := h.rows(model.FolderInbox)[0]
	holding, release := make(chan struct{}), make(chan struct{})
	go func() {
		_ = s.exclusive(ctx(), func(context.Context) error {
			close(holding)
			<-release
			return nil
		})
	}()
	<-holding
	background := make(chan bool, 1)
	go func() {
		_ = s.exclusive(ctx(), func(context.Context) error {
			background <- flaggedOnServer(h, row.UID)
			return nil
		})
	}()
	wait.Until(t, "the background's work to stand in line for the turn", func() bool { return s.lock.Waiting() == 1 })
	h.enqueue(model.SetFlagged(row.ID, true))
	done := make(chan error, 1)
	go func() { done <- s.RunActions(ctx()) }()
	wait.Until(t, "the queued change to wait for the turn as the owner's", s.lock.OwnerWaiting)
	close(release)
	must(t, <-done)
	if !<-background {
		t.Error("the background's work went before the queued change")
	}
}

// A sync holding the turn for a batch of new mail hands it over to a queued change at its next
// pause, not at the batch's end; the sync then goes on and brings in the rest.
func TestASyncBatchHandsTheTurnToAQueuedChange(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(mail("held before"), "INBOX")
	h.synced()
	row := h.rows(model.FolderInbox)[0]
	total := batch*2 + 1
	for i := range total - 1 {
		h.imap.Deliver(mail(fmt.Sprintf("m%03d", i)), "INBOX")
	}
	// The sync's SELECT is held, its turn taken: the queued change comes while it holds the turn,
	// before its batch.
	s := h.syncer()
	h.imap.ForgetServedCommands()
	h.imap.HoldSelects("INBOX")
	defer h.imap.ReleaseSelects()
	synced := make(chan error, 1)
	go func() { synced <- s.SyncFolder(ctx(), h.folder(model.FolderInbox).ID) }()
	wait.Until(t, "the sync to select the Inbox", func() bool { return countServed(h.imap.ServedCommands(), `SELECT "INBOX"`) > 0 })
	h.enqueue(model.SetFlagged(row.ID, true))
	ran := make(chan error, 1)
	go func() { ran <- s.RunActions(ctx()) }()
	wait.Until(t, "the queued change to wait for the turn as the owner's", s.lock.OwnerWaiting)
	h.imap.ReleaseSelects()
	must(t, wait.Recv(t, "the queued change", ran))
	held := len(h.rows(model.FolderInbox))
	if !flaggedOnServer(h, row.UID) {
		t.Fatal("the change did not reach the server")
	}
	// The change went at the batch's next pause: the batch was not done by then.
	if held >= 1+batch {
		t.Errorf("the queued change waited for the sync's whole batch (%d held)", held)
	}
	must(t, wait.Recv(t, "the sync", synced))
	if n := len(h.rows(model.FolderInbox)); n != total {
		t.Errorf("%d rows after the sync, want %d", n, total)
	}
}
