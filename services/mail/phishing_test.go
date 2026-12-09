// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/model"
)

// TestSyncMarksPhishing: a message the server already marks $Phishing (in any case) syncs marked;
// one without it, unmarked.
func TestSyncMarksPhishing(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	marked := h.imap.Deliver(mail("marked"), "INBOX")
	h.imap.Deliver(mail("plain"), "INBOX")
	side := h.side("INBOX")
	must(t, side.SetFlags(ctx(), []string{`$phishing`}, []uint32{marked}, true))
	side.Logout(ctx())
	h.synced()
	for _, r := range h.rows(model.FolderInbox) {
		if want := r.Subject == "marked"; r.IsPhishing != want {
			t.Errorf("%q phishing %v", r.Subject, r.IsPhishing)
		}
	}
}

// TestResyncTakesPhishing: $Phishing set on the server later marks the held message and is told
// as a change; taken away, the mark goes. With QRESYNC, CONDSTORE alone, and neither (the full
// flag fetch).
func TestResyncTakesPhishing(t *testing.T) {
	t.Parallel()
	for _, o := range []resyncOffer{offerQResync, offerCondstoreOnly, "none"} {
		t.Run(string(o), func(t *testing.T) {
			h := newHarness(t)
			if o == "none" {
				h.imap.WithholdModSeq("INBOX")
			} else {
				h.offer(o)
			}
			uid := h.imap.Deliver(mail("a"), "INBOX")
			h.synced()
			inbox := h.folder(model.FolderInbox).ID
			var told []model.MessageID
			var mu sync.Mutex
			s := NewSyncer(Config{Account: h.account, Store: h.store, Accounts: h.accounts, Lock: h.lock,
				Now: func() time.Time { return fixedNow }, Changes: func(c Change) {
					mu.Lock()
					told = append(told, c.Changed...)
					mu.Unlock()
				}})
			t.Cleanup(s.Retire)

			side := h.side("INBOX")
			must(t, side.SetFlags(ctx(), []string{`$Phishing`}, []uint32{uid}, true))
			side.Logout(ctx())
			must(t, s.SyncFolder(ctx(), inbox))
			row := h.rows(model.FolderInbox)[0]
			if !row.IsPhishing {
				t.Fatal("not marked")
			}
			mu.Lock()
			wasTold := slices.Contains(told, row.ID)
			mu.Unlock()
			if !wasTold {
				t.Error("the mark was not told")
			}

			side = h.side("INBOX")
			must(t, side.SetFlags(ctx(), []string{`$Phishing`}, []uint32{uid}, false))
			side.Logout(ctx())
			must(t, s.SyncFolder(ctx(), inbox))
			if h.rows(model.FolderInbox)[0].IsPhishing {
				t.Fatal("still marked")
			}
		})
	}
}

// TestAQueuedReportKeepsItsMark: Report phishing still queued (not yet told to the server) keeps
// the message marked through a fetch that does not run the queue, though the server's flags, read
// again for another change, lack $Phishing so far.
func TestAQueuedReportKeepsItsMark(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	uid := h.imap.Deliver(mail("a"), "INBOX")
	s := h.synced()
	id := h.rows(model.FolderInbox)[0].ID
	if _, err := h.store.Enqueue(ctx(), model.MoveReported(id, model.FolderInbox, model.ReportPhishing)); err != nil {
		t.Fatal(err)
	}
	side := h.side("INBOX")
	must(t, side.SetFlags(ctx(), []string{`\Seen`}, []uint32{uid}, true))
	side.Logout(ctx())
	must(t, s.FetchInbox(ctx()))
	if !h.rows(model.FolderInbox)[0].IsPhishing {
		t.Fatal("the fetch took the mark of a queued report away")
	}
	if p, err := h.store.Pending(ctx(), h.account.ID, 10); err != nil || len(p) != 1 {
		t.Fatalf("the report is not still queued: %d %v", len(p), err)
	}
}
