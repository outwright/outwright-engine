// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package activity

import (
	"sync"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
)

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

type told struct {
	mu    sync.Mutex
	lists [][]Work
	ends  []End
}

func (t *told) tell(_ model.AccountID, w []Work) {
	t.mu.Lock()
	t.lists = append(t.lists, w)
	t.mu.Unlock()
}

func (t *told) log(e End) {
	t.mu.Lock()
	t.ends = append(t.ends, e)
	t.mu.Unlock()
}

func (t *told) last() []Work {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.lists) == 0 {
		return nil
	}
	return t.lists[len(t.lists)-1]
}

func (t *told) count() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.lists)
}

func newBoard() (*Board, *clock, *told) {
	c := &clock{t: time.Date(2026, 12, 1, 7, 0, 0, 0, time.UTC)}
	t := &told{}
	return New(c.now, t.tell, t.log), c, t
}

const acct = model.AccountID("a1")

func TestBoardTellsStartProgressEnd(t *testing.T) {
	b, c, got := newBoard()
	p := b.Start(acct, KindFetchAhead, 7)
	if w := got.last(); len(w) != 1 || w[0].Kind != KindFetchAhead || w[0].Folder != 7 {
		t.Fatalf("after start: %+v", w)
	}
	c.add(2 * time.Second)
	p.Progress(3, 10)
	if w := got.last(); len(w) != 1 || w[0].Done != 3 || w[0].Total != 10 {
		t.Fatalf("after progress: %+v", w)
	}
	p.End("done", 3, 100)
	if w := got.last(); len(w) != 0 {
		t.Fatalf("after end: %+v", w)
	}
}

func TestBoardTellsAtMostOncePerSecond(t *testing.T) {
	b, c, got := newBoard()
	p := b.Start(acct, KindFetchAhead, 7)
	before := got.count()
	for i := range 50 {
		c.add(8 * time.Millisecond)
		p.Progress(i+1, 100)
	}
	if n := got.count() - before; n > 1 {
		t.Fatalf("told %d times within 400 ms", n)
	}
	c.add(time.Second)
	p.Progress(51, 100)
	if w := got.last(); len(w) != 1 || w[0].Done != 51 {
		t.Fatalf("after a second: %+v", w)
	}
}

func TestWatchListedOnlyWhileWaiting(t *testing.T) {
	b, _, got := newBoard()
	p := b.Start(acct, KindWatch, 0)
	if w := got.last(); len(w) != 0 {
		t.Fatalf("watching listed: %+v", w)
	}
	p.Wait(WaitNetwork)
	if w := got.last(); len(w) != 1 || w[0].Kind != KindWatch || w[0].Waiting != WaitNetwork {
		t.Fatalf("waiting watch: %+v", w)
	}
	p.Resume()
	if w := got.last(); len(w) != 0 {
		t.Fatalf("resumed watch listed: %+v", w)
	}
}

func TestPerMinuteAfterAMinute(t *testing.T) {
	b, c, got := newBoard()
	p := b.Start(acct, KindFetchAhead, 7)
	p.Progress(0, 1000)
	c.add(30 * time.Second)
	p.Progress(200, 1000)
	if w := got.last(); w[0].PerMinute != 0 {
		t.Fatalf("rate before a minute: %d", w[0].PerMinute)
	}
	c.add(30 * time.Second)
	p.Progress(410, 1000)
	if w := got.last(); w[0].PerMinute != 410 {
		t.Fatalf("rate after a minute: %d", w[0].PerMinute)
	}
}

func TestEndLogs(t *testing.T) {
	b, c, got := newBoard()
	p := b.Start(acct, KindFetchAhead, 7)
	c.add(3 * time.Second)
	p.End("done", 20, 4096)
	if len(got.ends) != 1 {
		t.Fatalf("ends: %+v", got.ends)
	}
	e := got.ends[0]
	if e.Account != acct || e.Kind != KindFetchAhead || e.Folder != 7 || e.Count != 20 || e.Bytes != 4096 || e.Reason != "done" || e.Took != 3*time.Second {
		t.Fatalf("end: %+v", e)
	}
}

func TestTwoPiecesBothListed(t *testing.T) {
	b, _, got := newBoard()
	b.Start(acct, KindFetchAhead, 7)
	s := b.Start(acct, KindSearch, 0)
	s.Wait(WaitServer)
	w := got.last()
	if len(w) != 2 || w[1].Kind != KindSearch || w[1].Waiting != WaitServer {
		t.Fatalf("two pieces: %+v", w)
	}
}

// Work is the account's work now, as it was last told: a client that asks gets what one that
// listens was told.
func TestWorkIsTheAccountsWorkNow(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 1, 7, 0, 0, 0, time.UTC)}
	b := New(c.now, nil, nil)
	if got := b.Work("a1"); len(got) != 0 {
		t.Fatalf("work at rest %+v", got)
	}
	p := b.Start("a1", KindFetchAhead, 7)
	c.add(time.Second)
	p.Progress(3, 10)
	watch := b.Start("a1", KindWatch, 0)
	got := b.Work("a1")
	if len(got) != 1 || got[0].Kind != KindFetchAhead || got[0].Folder != 7 || got[0].Done != 3 || got[0].Total != 10 {
		t.Errorf("work %+v", got)
	}
	watch.Wait(WaitNetwork)
	if got := b.Work("a1"); len(got) != 2 || got[1].Waiting != WaitNetwork {
		t.Errorf("work with a watch waiting %+v", got)
	}
	if got := b.Work("a2"); len(got) != 0 {
		t.Errorf("another account's work %+v", got)
	}
}

// Two tells at once arrive in the order the work changed: the last told is the account's work
// now, never an older list told late.
func TestTheLastToldIsTheNewest(t *testing.T) {
	a := model.AccountID("a")
	var mu sync.Mutex
	var last []Work
	// armed: the next tell is held (a busy broadcast) until hold closes.
	armed, first := false, false
	hold := make(chan struct{})
	b := New(time.Now, func(_ model.AccountID, w []Work) {
		mu.Lock()
		held := armed && !first
		if held {
			first = true
		}
		mu.Unlock()
		if held {
			// The first tell is slow on its way (a busy broadcast).
			<-hold
		}
		mu.Lock()
		last = w
		mu.Unlock()
	}, nil)
	p := b.Start(a, KindSync, 0)
	mu.Lock()
	armed = true
	mu.Unlock()
	var wg sync.WaitGroup
	wg.Go(func() { p.Wait(WaitServer) })
	wait.Until(t, "the first tell held on its way", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return first
	})
	wg.Go(p.Resume)
	// The resume's tell waits its turn behind the held one before that one goes on.
	wait.Until(t, "the resume's tell waiting its turn", func() bool { return b.tellsWaiting.Load() == 1 })
	close(hold)
	wait.Returns(t, "both tells done", wg.Wait)
	mu.Lock()
	defer mu.Unlock()
	if len(last) != 1 || last[0].Waiting != "" {
		t.Errorf("last told %+v, want the sync no longer waiting", last)
	}
}

// Work in a part of the account rather than one folder (its folder list, calendars, contacts, a
// move between protocols) is told and logged with that part, so a client can say what it is.
func TestAPieceInAnAreaIsToldAndLoggedWithIt(t *testing.T) {
	b, _, got := newBoard()
	p := b.StartIn(acct, KindSync, AreaCalendar)
	if w := got.last(); len(w) != 1 || w[0].Area != AreaCalendar || w[0].Folder != 0 {
		t.Fatalf("after start: %+v", w)
	}
	p.End("done", 0, 0)
	got.mu.Lock()
	defer got.mu.Unlock()
	if len(got.ends) != 1 || got.ends[0].Area != AreaCalendar {
		t.Fatalf("logged %+v", got.ends)
	}
}

// TestRunningListsUnendedPiecesWithTheirAge: the diagnostics report's running work is every piece
// not ended, with how far it got, what it waits on, and how long it has run.
func TestRunningListsUnendedPiecesWithTheirAge(t *testing.T) {
	b, c, _ := newBoard()
	fetch := b.Start(acct, KindFetchAhead, 7)
	done := b.Start(acct, KindSync, 7)
	fetch.Progress(0, 100)
	fetch.Wait(WaitConnection)
	done.End("", 0, 0)
	c.add(90 * time.Second)
	got := b.Running()
	if len(got) != 1 {
		t.Fatalf("running: %+v", got)
	}
	r := got[0]
	if r.Account != acct || r.Kind != KindFetchAhead || r.Folder != 7 || r.Done != 0 || r.Total != 100 ||
		r.Waiting != WaitConnection || r.For != 90*time.Second {
		t.Fatalf("running piece: %+v", r)
	}
}

// TestAnIdleWatchIsNotRunningWork: an idle watch is the account at rest, not work; a waiting one is.
func TestAnIdleWatchIsNotRunningWork(t *testing.T) {
	b, _, _ := newBoard()
	w := b.Start(acct, KindWatch, 0)
	if got := b.Running(); len(got) != 0 {
		t.Fatalf("an idle watch is running work: %+v", got)
	}
	w.Wait(WaitNetwork)
	if got := b.Running(); len(got) != 1 || got[0].Kind != KindWatch {
		t.Fatalf("a waiting watch is not running work: %+v", got)
	}
}

// TestUnendedHoldsAnIdleWatch: what a suspension still waits for is every piece not ended, an idle
// watch among them (a watch that has not let its connection go holds the pause as any work does).
func TestUnendedHoldsAnIdleWatch(t *testing.T) {
	b, _, _ := newBoard()
	b.Start(acct, KindWatch, 0)
	b.Start(acct, KindSync, 7).End("", 0, 0)
	got := b.Unended()
	if len(got) != 1 || got[0].Account != acct || got[0].Kind != KindWatch {
		t.Fatalf("unended: %+v", got)
	}
}
