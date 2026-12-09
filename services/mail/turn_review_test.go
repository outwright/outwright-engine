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

// Background work waiting for a connection does not hold the account's turn meanwhile: the
// owner's queued mark-read goes to the server while fetching ahead, and a sync, wait for one.
func TestBackgroundWaitingForAConnectionHoldsNoTurn(t *testing.T) {
	t.Parallel()
	for _, work := range []string{"fetching ahead", "a sync"} {
		t.Run(work, func(t *testing.T) {
			h := newHarness(t)
			h.deliverMany(3, 100)
			s := h.budgetSyncer(2)
			rows := h.rows(model.FolderInbox)
			// Background work holds its whole share (one of two): the next waits for a connection.
			held, err := borrowed(t, s.brokerNow(), RoleSync, "")
			must(t, err)
			done := make(chan error, 1)
			go func() {
				switch work {
				case "fetching ahead":
					ids := []model.MessageID{rows[0].ID, rows[1].ID}
					_, err := s.FetchAhead(ctx(), rows[0].Folder, ids, aheadAsk{Limit: 1 << 20})
					done <- err
				default:
					done <- s.SyncFolder(ctx(), rows[0].Folder)
				}
			}()
			wait.Until(t, "the background work never waited for a connection", func() bool { return s.brokerNow().waiting() == 1 })
			h.enqueue(model.SetRead(rows[2].ID, true))
			ran := make(chan error, 1)
			go func() { ran <- s.RunActions(ctx()) }()
			// The background's share is held: a mark-read behind it would never run.
			must(t, wait.Recv(t, "the owner's mark-read, which waited behind background work waiting for a connection", ran))
			if read := slices.ContainsFunc(h.imap.Messages("INBOX"), func(m imapserver.Message) bool {
				return m.UID == rows[2].UID && slices.Contains(m.Flags, `\Seen`)
			}); !read {
				t.Error("the mark-read did not reach the server")
			}
			held.Return(nil)
			must(t, <-done)
		})
	}
}

// A kept connection the server let go of while it was unused is replaced, and the set asked for
// again on a new one: fetching ahead neither fails nor stops for it.
func TestAKeptConnectionTheServerLetGoDoesNotStopFetchingAhead(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.deliverMany(3, 100)
	s := h.budgetSyncer(3)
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
	for _, r := range h.rows(model.FolderInbox) {
		ids = append(ids, r.ID)
	}
	var failed []error
	n, err := s.FetchAhead(ctx(), h.folder(model.FolderInbox).ID, ids, aheadAsk{Limit: 1 << 20,
		Each: func(_ model.MessageID, _ kept, err error) bool {
			if err != nil {
				failed = append(failed, err)
			}
			return true
		}})
	if err != nil || len(failed) > 0 {
		t.Fatalf("fetching ahead failed on a connection the server let go: %v %v", err, failed)
	}
	if n != len(ids) {
		t.Errorf("kept %d of %d", n, len(ids))
	}
}

// A search on the server takes its connection from fetching ahead at once, without waiting for the
// set under way to end, and the owner's queued changes do not wait behind a search.
func TestSearchNeitherWaitsForFetchingAheadNorHoldsTheQueue(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.deliverMany(3, 100)
	s := h.budgetSyncer(2)
	rows := h.rows(model.FolderInbox)
	h.imap.ForgetServedCommands()
	h.imap.HoldBodies()
	ahead := make(chan error, 1)
	go func() {
		_, err := s.FetchAhead(ctx(), rows[0].Folder, []model.MessageID{rows[0].ID, rows[1].ID}, aheadAsk{Limit: 1 << 20})
		ahead <- err
	}()
	wait.Until(t, "fetching ahead's set never reached the server", func() bool { return len(bodySets(h.imap.ServedCommands())) > 0 })
	defer h.imap.ReleaseBodies()
	// The set is held: a search that waited for it would never answer.
	var err error
	wait.Returns(t, "the search, which waited for fetching ahead's set", func() {
		_, err = s.SearchServer(ctx(), ServerQuery{Subject: []string{"nowhere"}}, 10)
	})
	must(t, err)
	h.imap.ReleaseBodies()
	must(t, <-ahead)

	// A search held: the owner's mark-read goes to the server meanwhile.
	h.imap.HoldSearches()
	defer h.imap.ReleaseSearches()
	searched := make(chan error, 1)
	go func() {
		_, err := s.SearchServer(ctx(), ServerQuery{Subject: []string{"nowhere"}}, 10)
		searched <- err
	}()
	wait.Until(t, "the search never borrowed a connection", func() bool { _, _, _, n := s.brokerNow().counts(); return n > 0 })
	h.enqueue(model.SetRead(rows[2].ID, true))
	ran := make(chan error, 1)
	go func() { ran <- s.RunActions(ctx()) }()
	must(t, wait.Recv(t, "the owner's mark-read, which waited behind a search", ran))
	h.imap.ReleaseSearches()
	must(t, wait.Recv(t, "the search", searched))
}
