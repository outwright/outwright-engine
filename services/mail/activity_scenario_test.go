// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"context"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/activity"
)

// onBoard is the activity board of a test: every piece of work ended, and every piece of work told.
type onBoard struct {
	mu    sync.Mutex
	ended []activity.End
	seen  []activity.Work
	last  map[model.AccountID][]activity.Work
	board *activity.Board
}

func newOnBoard(now func() time.Time) *onBoard {
	b := &onBoard{last: map[model.AccountID][]activity.Work{}}
	b.board = activity.New(now, func(a model.AccountID, work []activity.Work) {
		b.mu.Lock()
		defer b.mu.Unlock()
		b.last[a] = work
		b.seen = append(b.seen, work...)
	}, func(end activity.End) {
		b.mu.Lock()
		defer b.mu.Unlock()
		b.ended = append(b.ended, end)
	})
	return b
}

// shape puts the board on a coordinator.
func (b *onBoard) shape(cfg *CoordinatorConfig) { cfg.Board = b.board }

// ends are the pieces of work of kind k that ended.
func (b *onBoard) ends(k activity.Kind) []activity.End {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []activity.End
	for _, end := range b.ended {
		if end.Kind == k {
			out = append(out, end)
		}
	}
	return out
}

// told is whether any piece of work told so far is as match says.
func (b *onBoard) told(match func(activity.Work) bool) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.ContainsFunc(b.seen, match)
}

// forgetTold drops what was told so far.
func (b *onBoard) forgetTold() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.seen = nil
}

// now is the account's work as last told.
func (b *onBoard) now(a model.AccountID) []activity.Work {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.last[a])
}

// TestTheActivityBoard is what the coordinator puts on the board for the owner to see: each
// folder's sync and the folder list's, a search, the queue sent, fetching ahead with what it
// fetched, a move between protocols, the sync an open starts told as opened, and a watch that
// cannot watch told waiting.
func TestTheActivityBoard(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.AddFolder("Work", "")
	h.imap.AddFolder("Rest", "")
	h.imap.Deliver(mail("Findable"), "INBOX")
	var clock atomic.Int64
	clock.Store(fixedNow.UnixNano())
	b := newOnBoard(time.Now)
	c, _ := h.coordinator(b.shape, func(cfg *CoordinatorConfig) {
		cfg.Now = func() time.Time { return time.Unix(0, clock.Load()) }
		cfg.BackoffMin, cfg.BackoffMax = 5*time.Second, 5*time.Second
	})
	// A change queued before the start is sent by the start's replay, before anything else the
	// coordinator does: the first step waits for it.
	c.RefreshAll(ctx())
	flagged := h.rows(model.FolderInbox)[0].ID
	if _, err := c.Queue().Do(ctx(), model.SetFlagged(flagged, true)); err != nil {
		t.Fatal(err)
	}
	h.start(c)
	inbox := func() model.FolderID { return h.folderOf(h.account.ID, model.FolderInbox).ID }
	opened := func(id model.FolderID) func(activity.Work) bool {
		return func(x activity.Work) bool { return x.Kind == activity.KindSync && x.Folder == id && x.Opened }
	}

	if !t.Run("sending the queue is on the board, counting the changes it sent", func(t *testing.T) {
		wait.Until(t, "the queue's sends on the board", func() bool {
			return slices.ContainsFunc(b.ends(activity.KindQueue), func(end activity.End) bool { return end.Count == 1 })
		})
		if r, ok := h.message(flagged); !ok || !r.IsFlagged {
			t.Errorf("the change is not kept: %+v", r)
		}
	}) {
		return
	}

	if !t.Run("a refresh puts each folder's sync and the folder list's on the board, each with its account and folder", func(t *testing.T) {
		c.RefreshAll(ctx())
		syncs := b.ends(activity.KindSync)
		if !slices.ContainsFunc(syncs, func(end activity.End) bool {
			return end.Account == h.account.ID && end.Folder == inbox() && end.Reason == "done"
		}) {
			t.Errorf("no sync of the Inbox ended on the board: %+v", syncs)
		}
		if !slices.ContainsFunc(syncs, func(end activity.End) bool {
			return end.Account == h.account.ID && end.Area == activity.AreaFolders && end.Folder == 0 && end.Reason == "done"
		}) {
			t.Errorf("no sync of the folder list ended on the board: %+v", syncs)
		}
		if b.told(func(x activity.Work) bool { return x.Opened }) {
			t.Errorf("a refresh's sync was told as opened")
		}
	}) {
		return
	}

	if !t.Run("a search on the servers is on the board for each account it asks", func(t *testing.T) {
		_ = c.SearchServer(ctx(), query(t, "Findable"), 10, SearchWatch{})
		if got := b.ends(activity.KindSearch); len(got) != 1 || got[0].Account != h.account.ID {
			t.Errorf("searches on the board %+v", got)
		}
	}) {
		return
	}

	if !t.Run("the sync an open starts is told as opened, a refresh's, the loop's and the Inbox's are not", func(t *testing.T) {
		work, sent := h.folderAt("Work"), h.folderOf(h.account.ID, model.FolderSent)
		c.Show(ctx(), work.ID)
		wait.Until(t, "opening Work told no opened sync of it", func() bool { return b.told(opened(work.ID)) })
		wait.Until(t, "the open's sync of Work never ended", func() bool {
			return !slices.ContainsFunc(b.board.Work(h.account.ID), func(x activity.Work) bool { return x.Kind == activity.KindSync && x.Folder == work.ID })
		})
		// The folder on screen listed again once it is due syncs unmarked: only opening another
		// folder is told as opened.
		b.forgetTold()
		clock.Add(int64(WatchInterval + time.Second))
		c.Show(ctx(), work.ID)
		wait.Until(t, "listing Work again once due did not sync it", func() bool {
			return b.told(func(x activity.Work) bool { return x.Kind == activity.KindSync && x.Folder == work.ID })
		})
		if b.told(func(x activity.Work) bool { return x.Opened }) {
			t.Errorf("a re-sync of the folder on screen was told as opened")
		}
		// A kept folder (Sent) syncs at once when opened too; the Inbox, watched, syncs nothing.
		c.Show(ctx(), inbox())
		c.Show(ctx(), sent.ID)
		wait.Until(t, "opening Sent told no opened sync of it", func() bool { return b.told(opened(sent.ID)) })
		c.RefreshAll(ctx())
		if b.told(func(x activity.Work) bool { return x.Opened && x.Folder != work.ID && x.Folder != sent.ID }) {
			t.Errorf("a sync of another folder was told as opened")
		}
	}) {
		return
	}

	if !t.Run("the sync an open starts is the owner's and goes before the background's work waiting for the account's turn", func(t *testing.T) {
		rest := h.folderAt("Rest")
		h.imap.Deliver(mail("new at rest"), "Rest")
		syncer, _ := c.Syncer(h.account.ID)
		s := syncer.(*Syncer)
		holding, release := make(chan struct{}), make(chan struct{})
		t.Cleanup(func() {
			select {
			case <-release:
			default:
				close(release)
			}
		})
		go func() {
			_ = s.exclusive(ctx(), func(context.Context) error {
				close(holding)
				<-release
				return nil
			})
		}()
		wait.Recv(t, "the turn to be held", holding)
		inLine := s.lock.Waiting()
		background := make(chan bool, 1)
		go func() {
			_ = s.exclusive(ctx(), func(context.Context) error {
				background <- len(h.rowsIn(rest.ID)) > 0
				return nil
			})
		}()
		wait.Until(t, "the background's work to stand in line for the account's turn", func() bool { return s.lock.Waiting() > inLine })
		c.Show(ctx(), rest.ID)
		// The open's sync waits for the turn as the owner's before the turn is handed on: no clock
		// decides whether it has queued yet.
		wait.Until(t, "the open's sync to wait for the account's turn as the owner's", s.lock.OwnerWaiting)
		close(release)
		if !wait.Recv(t, "the background's work", background) {
			t.Error("the background's work went before the open's sync")
		}
	}) {
		return
	}

	if !t.Run("a watch that cannot reach the server is on the board, waiting", func(t *testing.T) {
		h.idling()
		wait.Until(t, "an account watching is not at rest", func() bool { return len(b.now(h.account.ID)) == 0 })
		h.imap.Stop()
		wait.Until(t, "a watch that cannot watch is not waiting on the board", func() bool {
			return slices.ContainsFunc(b.now(h.account.ID), func(x activity.Work) bool {
				return x.Kind == activity.KindWatch && x.Waiting != ""
			})
		})
	}) {
		return
	}

	if !t.Run("a move between IMAP and JMAP is on the board as a sync in the protocol area", func(t *testing.T) {
		m := newMoving(t)
		m.both("INBOX", "Inbox", msg{subject: "hello", id: "a@example.org"}.bytes(), daysAgo(1), "")
		mb := newOnBoard(time.Now)
		mc, _ := m.coordinator(mb.shape)
		m.imapSynced(mc)
		m.decide(mc)
		if got := m.via(); got != model.MailViaJMAP {
			t.Fatalf("the account comes over %s, want jmap", got)
		}
		for _, end := range mb.ends(activity.KindSync) {
			if end.Folder == 0 && end.Area == "" {
				t.Errorf("a sync in no folder and no area: %+v", end)
			}
		}
		if !slices.ContainsFunc(mb.ends(activity.KindSync), func(end activity.End) bool {
			return end.Area == activity.AreaProtocol && end.Account == m.account.ID
		}) {
			t.Errorf("no move on the board: %+v", mb.ends(activity.KindSync))
		}
	}) {
		return
	}

	t.Run("fetching ahead is on the board with what it fetched, and a folder waiting for another's run is told waiting", func(t *testing.T) {
		a := newHarness(t)
		s := a.ahead()
		ids := a.hold(
			heldRow{kind: model.FolderInbox, uid: 1, days: 1},
			heldRow{kind: model.FolderInbox, uid: 2, days: 2},
			heldRow{kind: model.FolderArchive, uid: 1, days: 2, read: true},
		)
		ab := newOnBoard(time.Now)
		ac, _ := a.coordinator(ab.shape)
		// The Archive's body waits for the test, so its folder's run lasts while the test looks.
		looked := make(chan struct{})
		t.Cleanup(func() {
			select {
			case <-looked:
			default:
				close(looked)
			}
		})
		var holdArchive atomic.Bool
		holdArchive.Store(true)
		s.waits = func(ctx context.Context) {
			s.mu.Lock()
			archive := s.asked[len(s.asked)-1] == ids[2]
			s.mu.Unlock()
			if !archive || !holdArchive.Load() {
				return
			}
			select {
			case <-looked:
			case <-ctx.Done():
			}
		}
		inboxID := a.folderOf(a.account.ID, model.FolderInbox).ID
		archiveID := a.folderOf(a.account.ID, model.FolderArchive).ID
		done := make(chan struct{})
		go func() {
			ac.prefetch(ctx(), s)
			close(done)
		}()
		wait.Until(t, "the Inbox's piece told waiting while the Archive's run goes on", func() bool {
			seen := ab.board.Work(a.account.ID)
			var in, ar *activity.Work
			for i := range seen {
				switch seen[i].Folder {
				case inboxID:
					in = &seen[i]
				case archiveID:
					ar = &seen[i]
				}
			}
			return in != nil && ar != nil && ar.Waiting == "" && in.Waiting == activity.WaitConnection
		})
		close(looked)
		wait.Recv(t, "the pass to end", done)
		ahead := ab.ends(activity.KindFetchAhead)
		if len(ahead) == 0 || ahead[0].Bytes <= 0 || ahead[0].Account != a.account.ID {
			t.Errorf("fetching ahead's ends %+v", ahead)
		}
		total := 0
		for _, end := range ahead {
			total += end.Count
		}
		if total != 3 {
			t.Errorf("the ends count %d bodies fetched, want 3", total)
		}
	})
}
