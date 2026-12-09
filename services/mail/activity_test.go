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

// ends is a board's log: every piece of work that ended.
type ends struct {
	mu   sync.Mutex
	list []activity.End
}

func (e *ends) log(end activity.End) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.list = append(e.list, end)
}

func (e *ends) of(k activity.Kind) []activity.End {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []activity.End
	for _, end := range e.list {
		if end.Kind == k {
			out = append(out, end)
		}
	}
	return out
}

// onBoard is a coordinator config shape giving it a board that logs into the returned ends.
func onBoard() (func(*CoordinatorConfig), *ends) {
	e := &ends{}
	board := activity.New(time.Now, nil, e.log)
	return func(cfg *CoordinatorConfig) { cfg.Board = board }, e
}

// A refresh puts each folder's sync on the board, and each ends with the account and the folder.
func TestEachFoldersSyncIsOnTheBoard(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(mail("on the board"), "INBOX")
	shape, e := onBoard()
	c, _ := h.coordinator(shape)
	c.RefreshAll(ctx())
	syncs := e.of(activity.KindSync)
	inbox := h.folderOf(h.account.ID, model.FolderInbox).ID
	if !slices.ContainsFunc(syncs, func(end activity.End) bool {
		return end.Account == h.account.ID && end.Folder == inbox && end.Reason == "done"
	}) {
		t.Errorf("no sync of the Inbox ended on the board: %+v", syncs)
	}
}

// Fetching ahead is on the board, and its end counts the bodies it fetched and their bytes.
func TestFetchingAheadIsOnTheBoardWithWhatItFetched(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.ahead()
	h.hold(
		heldRow{kind: model.FolderInbox, uid: 1, days: 1},
		heldRow{kind: model.FolderInbox, uid: 2, days: 2},
	)
	shape, e := onBoard()
	c, _ := h.coordinator(shape)
	c.prefetch(ctx(), s)
	ahead := e.of(activity.KindFetchAhead)
	if len(ahead) != 1 || ahead[0].Count != 2 || ahead[0].Bytes <= 0 || ahead[0].Account != h.account.ID {
		t.Errorf("fetching ahead's ends %+v", ahead)
	}
}

// A search on the servers is on the board for each account it asks.
func TestASearchOnTheServerIsOnTheBoard(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(mail("Findable"), "INBOX")
	shape, e := onBoard()
	c, _ := h.coordinator(shape)
	c.RefreshAll(ctx())
	h.start(c)
	_ = c.SearchServer(ctx(), query(t, "Findable"), 10, SearchWatch{})
	if got := e.of(activity.KindSearch); len(got) != 1 || got[0].Account != h.account.ID {
		t.Errorf("searches on the board %+v", got)
	}
}

// Sending the queue is on the board, counting the changes it sent.
func TestSendingTheQueueIsOnTheBoard(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(mail("flag me"), "INBOX")
	shape, e := onBoard()
	c, _ := h.coordinator(shape)
	c.RefreshAll(ctx())
	id := h.rows(model.FolderInbox)[0].ID
	if _, err := c.Queue().Do(ctx(), model.SetFlagged(id, true)); err != nil {
		t.Fatal(err)
	}
	// Queued before the start: the start's replay sends it.
	h.start(c)
	wait.Until(t, "the queue's sends on the board", func() bool {
		return slices.ContainsFunc(e.of(activity.KindQueue), func(end activity.End) bool { return end.Count == 1 })
	})
}

// toldWork is a board's tells: each account's work as last told.
type toldWork struct {
	mu   sync.Mutex
	last map[model.AccountID][]activity.Work
}

func (w *toldWork) tell(a model.AccountID, work []activity.Work) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.last == nil {
		w.last = map[model.AccountID][]activity.Work{}
	}
	w.last[a] = work
}

func (w *toldWork) now(a model.AccountID) []activity.Work {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.last[a])
}

// Watching that works is the account at rest; a watch that cannot reach the server is on the
// board, waiting.
func TestAWatchThatCannotWatchIsOnTheBoardWaiting(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	w := &toldWork{}
	board := activity.New(time.Now, w.tell, nil)
	c, _ := h.coordinator(func(cfg *CoordinatorConfig) {
		cfg.Board = board
		cfg.BackoffMin, cfg.BackoffMax = 5*time.Second, 5*time.Second
	})
	h.start(c)
	h.idling()
	wait.Until(t, "an account watching is not at rest", func() bool { return len(w.now(h.account.ID)) == 0 })
	h.imap.Stop()
	waiting := func() bool {
		return slices.ContainsFunc(w.now(h.account.ID), func(x activity.Work) bool {
			return x.Kind == activity.KindWatch && x.Waiting != ""
		})
	}
	wait.Until(t, "a watch that cannot watch is not waiting on the board", waiting)
}

// A refresh puts the folder list's sync on the board as its own piece, in the folders area.
func TestTheFolderListsSyncIsOnTheBoard(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	shape, e := onBoard()
	c, _ := h.coordinator(shape)
	c.RefreshAll(ctx())
	if !slices.ContainsFunc(e.of(activity.KindSync), func(end activity.End) bool {
		return end.Account == h.account.ID && end.Area == activity.AreaFolders && end.Folder == 0 && end.Reason == "done"
	}) {
		t.Errorf("no sync of the folder list ended on the board: %+v", e.of(activity.KindSync))
	}
}

// A move between IMAP and JMAP is on the board as a sync in the protocol area, never as a sync
// that says nothing of what it is.
func TestAMoveBetweenProtocolsIsOnTheBoard(t *testing.T) {
	t.Parallel()
	m := newMoving(t)
	m.both("INBOX", "Inbox", msg{subject: "hello", id: "a@example.org"}.bytes(), daysAgo(1), "")
	shape, e := onBoard()
	c, _ := m.coordinator(shape)
	m.imapSynced(c)
	m.decide(c)
	if got := m.via(); got != model.MailViaJMAP {
		t.Fatalf("the account comes over %s, want jmap", got)
	}
	for _, end := range e.of(activity.KindSync) {
		if end.Folder == 0 && end.Area == "" {
			t.Errorf("a sync in no folder and no area: %+v", end)
		}
	}
	if !slices.ContainsFunc(e.of(activity.KindSync), func(end activity.End) bool {
		return end.Area == activity.AreaProtocol && end.Account == m.account.ID
	}) {
		t.Errorf("no move on the board: %+v", e.of(activity.KindSync))
	}
}

// toldAll is a board's tells: every piece ever told, of any account.
type toldAll struct {
	mu   sync.Mutex
	seen []activity.Work
}

func (w *toldAll) tell(_ model.AccountID, work []activity.Work) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.seen = append(w.seen, work...)
}

func (w *toldAll) any(match func(activity.Work) bool) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.ContainsFunc(w.seen, match)
}

// The sync that opening a folder starts is told as opened, so a client shows it on the list; the
// syncs of the loop and of a refresh are not.
func TestTheSyncAnOpenStartsIsToldAsOpened(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.AddFolder("Work", "")
	h.imap.Deliver(mail("in the inbox"), "INBOX")
	w := &toldAll{}
	board := activity.New(time.Now, w.tell, nil)
	c, _ := h.coordinator(func(cfg *CoordinatorConfig) { cfg.Board = board })
	c.RefreshAll(ctx())
	inbox := h.folderOf(h.account.ID, model.FolderInbox).ID
	if w.any(func(x activity.Work) bool { return x.Opened }) {
		t.Errorf("a refresh's sync was told as opened: %+v", w.seen)
	}
	h.start(c)
	work := h.folderAt("Work")
	c.Show(ctx(), work.ID)
	wait.Until(t, "opening Work told no opened sync of it", func() bool {
		return w.any(func(x activity.Work) bool { return x.Kind == activity.KindSync && x.Folder == work.ID && x.Opened })
	})
	c.Show(ctx(), inbox)
	c.RefreshAll(ctx())
	if w.any(func(x activity.Work) bool { return x.Opened && x.Folder != work.ID }) {
		t.Errorf("a sync of another folder was told as opened: %+v", w.seen)
	}
}

// Listing the folder on screen again once it is due for another sync syncs it unmarked: only an
// open of another folder is told as opened, never the re-syncs while it stays on screen.
func TestAReSyncOfTheFolderOnScreenIsNotToldAsOpened(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.AddFolder("Work", "")
	w := &toldAll{}
	board := activity.New(time.Now, w.tell, nil)
	var clock atomic.Int64
	clock.Store(fixedNow.UnixNano())
	c, _ := h.coordinator(func(cfg *CoordinatorConfig) {
		cfg.Board = board
		cfg.Now = func() time.Time { return time.Unix(0, clock.Load()) }
	})
	c.RefreshAll(ctx())
	h.start(c)
	work := h.folderAt("Work")
	syncOfWork := func(x activity.Work) bool { return x.Kind == activity.KindSync && x.Folder == work.ID }
	c.Show(ctx(), work.ID)
	wait.Until(t, "opening Work told no opened sync of it", func() bool { return w.any(func(x activity.Work) bool { return syncOfWork(x) && x.Opened }) })
	wait.Until(t, "the open's sync of Work never ended", func() bool { return !slices.ContainsFunc(board.Work(h.account.ID), syncOfWork) })
	w.mu.Lock()
	w.seen = nil
	w.mu.Unlock()
	clock.Add(int64(WatchInterval + time.Second))
	c.Show(ctx(), work.ID)
	wait.Until(t, "listing Work again once due did not sync it", func() bool { return w.any(syncOfWork) })
	if w.any(func(x activity.Work) bool { return x.Opened }) {
		t.Errorf("a re-sync of the folder on screen was told as opened: %+v", w.seen)
	}
}

// Opening a folder kept in step in the background (Sent) syncs it at once too, told as opened;
// opening the Inbox syncs nothing (it is watched, its mail comes at once).
func TestOpeningAKeptFolderSyncsItButTheInboxIsWatched(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	w := &toldAll{}
	board := activity.New(time.Now, w.tell, nil)
	c, _ := h.coordinator(func(cfg *CoordinatorConfig) { cfg.Board = board })
	c.RefreshAll(ctx())
	h.start(c)
	sent := h.folderOf(h.account.ID, model.FolderSent)
	inbox := h.folderOf(h.account.ID, model.FolderInbox)
	c.Show(ctx(), inbox.ID)
	c.Show(ctx(), sent.ID)
	wait.Until(t, "opening Sent told no opened sync of it", func() bool {
		return w.any(func(x activity.Work) bool { return x.Kind == activity.KindSync && x.Folder == sent.ID && x.Opened })
	})
	if w.any(func(x activity.Work) bool { return x.Opened && x.Folder == inbox.ID }) {
		t.Errorf("opening the Inbox synced it: %+v", w.seen)
	}
}

// The sync an open starts is the owner's: it takes the account's turn before the background's
// work waiting for it.
func TestTheSyncAnOpenStartsGoesBeforeTheBackgroundsWaitingWork(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.AddFolder("Work", "")
	board := activity.New(time.Now, func(model.AccountID, []activity.Work) {}, nil)
	c, _ := h.coordinator(func(cfg *CoordinatorConfig) { cfg.Board = board })
	c.RefreshAll(ctx())
	h.start(c)
	work := h.folderAt("Work")
	h.imap.Deliver(mail("new at work"), "Work")
	syncer, _ := c.Syncer(h.account.ID)
	s := syncer.(*Syncer)
	holding, release := make(chan struct{}), make(chan struct{})
	go func() {
		_ = s.exclusive(ctx(), func(context.Context) error {
			close(holding)
			<-release
			return nil
		})
	}()
	<-holding
	inLine := s.lock.Waiting()
	background := make(chan bool, 1)
	go func() {
		_ = s.exclusive(ctx(), func(context.Context) error {
			background <- len(h.rowsIn(work.ID)) > 0
			return nil
		})
	}()
	wait.Until(t, "the background's work to stand in line for the account's turn", func() bool { return s.lock.Waiting() > inLine })
	c.Show(ctx(), work.ID)
	// The open's sync waits for the turn as the owner's before the turn is handed on: no clock
	// decides whether it has queued yet.
	func() {
		defer close(release)
		wait.Until(t, "the open's sync to wait for the account's turn as the owner's", s.lock.OwnerWaiting)
	}()
	if !<-background {
		t.Error("the background's work went before the open's sync")
	}
}

// While one folder's bodies are fetched ahead, another folder's piece of the same pass waits: its
// count, which cannot move meanwhile, is never told as coming in.
func TestAFolderWaitingForAnothersRunIsToldAsWaiting(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.ahead()
	ids := h.hold(
		heldRow{kind: model.FolderInbox, uid: 1, days: 1},
		heldRow{kind: model.FolderArchive, uid: 1, days: 2, read: true},
	)
	board := activity.New(time.Now, nil, nil)
	c, _ := h.coordinator(func(cfg *CoordinatorConfig) { cfg.Board = board })
	// The Archive's body waits for the test, so its folder's run lasts while the test looks.
	looked := make(chan struct{})
	s.waits = func(ctx context.Context) {
		s.mu.Lock()
		archive := s.asked[len(s.asked)-1] == ids[1]
		s.mu.Unlock()
		if !archive {
			return
		}
		select {
		case <-looked:
		case <-ctx.Done():
		}
	}
	inbox := h.folderOf(h.account.ID, model.FolderInbox).ID
	archive := h.folderOf(h.account.ID, model.FolderArchive).ID
	done := make(chan struct{})
	go func() {
		c.prefetch(ctx(), s)
		close(done)
	}()
	wait.Until(t, "the Inbox's piece told waiting while the Archive's run goes on", func() bool {
		seen := board.Work(h.account.ID)
		var in, ar *activity.Work
		for i := range seen {
			switch seen[i].Folder {
			case inbox:
				in = &seen[i]
			case archive:
				ar = &seen[i]
			}
		}
		return in != nil && ar != nil && ar.Waiting == "" && in.Waiting == activity.WaitConnection
	})
	close(looked)
	wait.Recv(t, "the pass to end", done)
}
