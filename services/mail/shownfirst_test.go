// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"slices"
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/accounts"
)

// The owner's Sync of the folder on screen (sync.refresh of what is shown) goes before the
// background's syncs waiting for the account's turn: it is the next to have the turn.
func TestTheShownFolderGoesBeforeTheBackgroundsSyncs(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(mail("in the Inbox"), "INBOX")
	h.imap.Deliver(msg{subject: "sent", from: "jk@example.org"}.bytes(), "Sent")
	locks := &accounts.Locks{}
	c, _ := h.coordinator(func(cfg *CoordinatorConfig) { cfg.Locks = locks; cfg.Budget = Budget{Total: 4} })
	c.RefreshAll(ctx())
	s, ok := c.Syncer(h.account.ID)
	if !ok {
		t.Fatal("no syncer")
	}
	turn := locks.For(h.account.ID)
	// A background sync holds the account's turn, and another waits for it.
	must(t, turn.Acquire(ctx()))
	h.imap.ForgetServedCommands()
	background := make(chan error, 1)
	go func() { background <- s.SyncFolder(ctx(), h.folder(model.FolderSent).ID) }()
	wait.Until(t, "the background sync to wait for the turn", func() bool { return turn.Waiting() == 1 })
	// Then the owner asks for the Inbox on screen.
	shown := make(chan struct{})
	go func() {
		c.RefreshShown(ctx(), InFolder(h.folder(model.FolderInbox).ID))
		close(shown)
	}()
	wait.Until(t, "the shown folder's sync to wait for the turn as the owner's", turn.OwnerWaiting)
	turn.Release()
	wait.Recv(t, "the shown folder's sync", shown)
	must(t, wait.Recv(t, "the background sync", background))
	inbox, sent := -1, -1
	for i, line := range h.imap.ServedCommands() {
		switch {
		case inbox < 0 && strings.Contains(line, `SELECT "INBOX"`):
			inbox = i
		case sent < 0 && strings.Contains(line, `SELECT "SENT"`):
			sent = i
		}
	}
	if inbox < 0 || sent < 0 || inbox > sent {
		t.Errorf("served %v: the shown Inbox did not go first", slices.Clip(h.imap.ServedCommands()))
	}
}
