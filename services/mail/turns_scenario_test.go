// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"slices"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
)

// budgetSyncer is a syncer of the harness's account within total connections, synced, retired at
// the test's end.
func (h *harness) budgetSyncer(total int) *Syncer {
	h.t.Helper()
	s := NewSyncer(Config{Account: h.account, Store: h.store, Accounts: h.accounts, Lock: h.lock,
		Now: func() time.Time { return fixedNow }, Budget: Budget{Total: total}})
	h.t.Cleanup(s.Retire)
	must(h.t, s.SyncFolders(ctx()))
	must(h.t, s.SyncFolder(ctx(), h.folder(model.FolderInbox).ID))
	return s
}

// TestTheOwnersWorkGoesFirstWithFewConnections is an account with only a few connections to its
// server: the queue's run, the owner's changes and a search go before background work, whatever the
// background holds or waits for, and a connection the server let go of is replaced.
func TestTheOwnersWorkGoesFirstWithFewConnections(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.deliverMany(4, 100)
	h.imap.Deliver(mail("to read"), "INBOX")
	data := draftData(t, "")
	serverDraft := h.imap.Deliver(data, "Drafts", `\Draft`, `\Seen`)
	s := h.budgetSyncer(3)
	inbox := h.folder(model.FolderInbox).ID

	// 1. A kept connection the server let go of is replaced; fetching ahead neither fails nor stops.
	b := s.brokerNow()
	b.mu.Lock()
	pooled := len(b.idle)
	for _, c := range b.idle {
		_ = c.client.Close()
	}
	b.mu.Unlock()
	if pooled == 0 {
		t.Fatal("no connection was kept to let go of")
	}
	var ids []model.MessageID
	rowsNow := h.rows(model.FolderInbox)
	for _, r := range rowsNow[:3] {
		ids = append(ids, r.ID)
	}
	var failed []error
	n, err := s.FetchAhead(ctx(), inbox, ids, aheadAsk{Limit: 1 << 20, Each: func(_ model.MessageID, _ kept, err error) bool {
		if err != nil {
			failed = append(failed, err)
		}
		return true
	}})
	if err != nil || len(failed) > 0 || n != len(ids) {
		t.Fatalf("fetching ahead on a connection the server let go: %v %v, kept %d of %d", err, failed, n, len(ids))
	}

	// 2. A search takes its connection at once, without waiting for the set under way, and the owner's
	// queued change does not wait behind a held search.
	var unread model.MessageRow
	for _, r := range rowsNow {
		if r.Subject == "to read" {
			unread = r
		}
	}
	h.imap.ForgetServedCommands()
	h.imap.HoldBodies()
	ahead := make(chan error, 1)
	rest := []model.MessageID{rowsNow[3].ID}
	go func() { _, err := s.FetchAhead(ctx(), inbox, rest, aheadAsk{Limit: 1 << 20}); ahead <- err }()
	wait.Until(t, "fetching ahead's set to reach the server", func() bool { return len(bodySets(h.imap.ServedCommands())) > 0 })
	wait.Returns(t, "the search, which waited for fetching ahead's set", func() {
		_, err = s.SearchServer(ctx(), ServerQuery{Subject: []string{"nowhere"}}, 10)
	})
	must(t, err)
	h.imap.ReleaseBodies()
	must(t, wait.Recv(t, "fetching ahead", ahead))
	h.imap.HoldSearches()
	searched := make(chan error, 1)
	go func() {
		_, err := s.SearchServer(ctx(), ServerQuery{Subject: []string{"nowhere"}}, 10)
		searched <- err
	}()
	wait.Until(t, "the search to borrow a connection", func() bool { _, _, _, n := b.counts(); return n > 0 })
	h.enqueue(model.SetRead(unread.ID, true))
	ran := make(chan error, 1)
	go func() { ran <- s.RunActions(ctx()) }()
	must(t, wait.Recv(t, "the owner's mark-read, which waited behind a search", ran))
	h.imap.ReleaseSearches()
	must(t, wait.Recv(t, "the search", searched))
	if !slices.ContainsFunc(h.imap.Messages("INBOX"), func(m imapserver.Message) bool { return m.UID == unread.UID && slices.Contains(m.Flags, `\Seen`) }) {
		t.Error("the mark-read did not reach the server")
	}

	// 3. The queue's run never waits on work waiting for its turn: with the watch holding its share
	// and a sync and two of the owner's actions holding leases while they wait for the turn, the run
	// still sends its changes and files the sent copy.
	must(t, s.SyncFolder(ctx(), h.folder(model.FolderDrafts).ID))
	h.enqueue(model.Send(h.localDraft(serverDraft, data, "draft1@example.org")))
	h.enqueue(model.SetRead(rowsNow[0].ID, true))
	watch, err := borrowed(t, b, RoleWatch, "INBOX")
	must(t, err)
	defer watch.Return(nil)
	must(t, h.lock.Acquire(ctx()))
	done := make(chan error, 1)
	go func() { done <- s.RunActions(ctx()) }()
	wait.Until(t, "the queue's run to stand first in line for the turn", func() bool { return h.lock.Waiting() == 1 })
	others := make(chan error, 3)
	go func() { others <- s.SyncFolder(ctx(), inbox) }()
	go func() { _, err := s.Older(ctx(), inbox, 1); others <- err }()
	wait.Until(t, "the sync and the owner's action to take their leases", func() bool { open, _, _, _ := b.counts(); return open == 3 })
	go func() { _, err := s.Older(ctx(), inbox, 1); others <- err }()
	wait.Until(t, "the second owner's action to wait, for a connection or the turn", func() bool { return b.waiting() == 1 || h.lock.Waiting() == 4 })
	h.lock.Release()
	must(t, wait.Recv(t, "the queue's run, which waited for a connection only work waiting for its turn could give back", done))
	for range 3 {
		must(t, wait.Recv(t, "the sync or the owner's action", others))
	}
	if len(h.pending()) != 0 || len(h.imap.Messages("Sent")) != 1 {
		t.Errorf("%d changes left queued, %d copies in Sent", len(h.pending()), len(h.imap.Messages("Sent")))
	}
	watch.Return(nil)

	// 4. Background work waiting for a connection holds no turn: the owner's queued mark-read goes
	// to the server while fetching ahead, and a sync, wait for one.
	for _, work := range []string{"fetching ahead", "a sync"} {
		k := newHarness(t)
		k.deliverMany(3, 100)
		ks := k.budgetSyncer(2)
		rows := k.rows(model.FolderInbox)
		held, err := borrowed(t, ks.brokerNow(), RoleSync, "")
		must(t, err)
		finished := make(chan error, 1)
		go func() {
			if work == "fetching ahead" {
				_, err := ks.FetchAhead(ctx(), rows[0].Folder, []model.MessageID{rows[0].ID, rows[1].ID}, aheadAsk{Limit: 1 << 20})
				finished <- err
				return
			}
			finished <- ks.SyncFolder(ctx(), rows[0].Folder)
		}()
		wait.Until(t, work+" to wait for a connection", func() bool { return ks.brokerNow().waiting() == 1 })
		k.enqueue(model.SetRead(rows[2].ID, true))
		run := make(chan error, 1)
		go func() { run <- ks.RunActions(ctx()) }()
		must(t, wait.Recv(t, "the owner's mark-read, which waited behind "+work+" waiting for a connection", run))
		if !slices.ContainsFunc(k.imap.Messages("INBOX"), func(m imapserver.Message) bool { return m.UID == rows[2].UID && slices.Contains(m.Flags, `\Seen`) }) {
			t.Errorf("%s: the mark-read did not reach the server", work)
		}
		held.Return(nil)
		must(t, wait.Recv(t, work, finished))
	}
}
