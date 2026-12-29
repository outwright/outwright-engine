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

// TestBoardFollowsAPiece is the board of what the engine does unasked: a piece started, moved on
// and ended is told and logged, at most once a second, with watches listed only while they wait.
func TestBoardFollowsAPiece(t *testing.T) {
	b, c, got := newBoard()

	if !t.Run("start, progress and end are told, the end logged with its figures", func(t *testing.T) {
		p := b.Start(acct, KindFetchAhead, 7)
		if w := got.last(); len(w) != 1 || w[0].Kind != KindFetchAhead || w[0].Folder != 7 {
			t.Fatalf("after start: %+v", w)
		}
		c.add(2 * time.Second)
		p.Progress(3, 10)
		if w := got.last(); len(w) != 1 || w[0].Done != 3 || w[0].Total != 10 {
			t.Fatalf("after progress: %+v", w)
		}
		c.add(3 * time.Second)
		p.End("done", 20, 4096)
		if w := got.last(); len(w) != 0 {
			t.Fatalf("after end: %+v", w)
		}
		got.mu.Lock()
		defer got.mu.Unlock()
		if len(got.ends) != 1 {
			t.Fatalf("ends: %+v", got.ends)
		}
		e := got.ends[0]
		if e.Account != acct || e.Kind != KindFetchAhead || e.Folder != 7 || e.Count != 20 || e.Bytes != 4096 || e.Reason != "done" || e.Took != 5*time.Second {
			t.Fatalf("end: %+v", e)
		}
	}) {
		return
	}
	if !t.Run("progress is told at most once a second", func(t *testing.T) {
		p := b.Start(acct, KindFetchAhead, 7)
		before := got.count()
		for i := range 5 {
			c.add(100 * time.Millisecond)
			p.Progress(i+1, 100)
		}
		if n := got.count() - before; n > 1 {
			t.Fatalf("told %d times within 500 ms", n)
		}
		c.add(time.Second)
		p.Progress(51, 100)
		if w := got.last(); len(w) != 1 || w[0].Done != 51 {
			t.Fatalf("after a second: %+v", w)
		}
		p.End("", 0, 0)
	}) {
		return
	}
	if !t.Run("two pieces are both listed, the account's work is what was last told", func(t *testing.T) {
		fetch := b.Start(acct, KindFetchAhead, 7)
		c.add(time.Second)
		fetch.Progress(3, 10)
		search := b.Start(acct, KindSearch, 0)
		search.Wait(WaitServer)
		w := got.last()
		if len(w) != 2 || w[1].Kind != KindSearch || w[1].Waiting != WaitServer {
			t.Fatalf("two pieces: %+v", w)
		}
		work := b.Work(acct)
		if len(work) != 2 || work[0].Kind != KindFetchAhead || work[0].Folder != 7 || work[0].Done != 3 || work[0].Total != 10 {
			t.Errorf("work %+v", work)
		}
		if other := b.Work("a2"); len(other) != 0 {
			t.Errorf("another account's work %+v", other)
		}
		running := b.Running()
		if len(running) != 2 {
			t.Fatalf("running: %+v", running)
		}
		c.add(90 * time.Second)
		if r := b.Running()[0]; r.Account != acct || r.Kind != KindFetchAhead || r.Folder != 7 || r.Total != 10 || r.For != 91*time.Second {
			t.Fatalf("running piece: %+v", r)
		}
		fetch.End("", 0, 0)
		search.End("", 0, 0)
		if work := b.Work(acct); len(work) != 0 {
			t.Errorf("work at rest %+v", work)
		}
	}) {
		return
	}
	if !t.Run("a piece in an area is told and logged with it", func(t *testing.T) {
		p := b.StartIn(acct, KindSync, AreaCalendar)
		if w := got.last(); len(w) != 1 || w[0].Area != AreaCalendar || w[0].Folder != 0 {
			t.Fatalf("after start: %+v", w)
		}
		p.End("done", 0, 0)
		got.mu.Lock()
		defer got.mu.Unlock()
		if last := got.ends[len(got.ends)-1]; last.Area != AreaCalendar {
			t.Fatalf("logged %+v", last)
		}
	}) {
		return
	}
	if !t.Run("a watch is listed only while it waits, and an unended idle watch holds a suspension", func(t *testing.T) {
		w := b.Start(acct, KindWatch, 0)
		if told := got.last(); len(told) != 0 {
			t.Fatalf("watching listed: %+v", told)
		}
		if run := b.Running(); len(run) != 0 {
			t.Fatalf("an idle watch is running work: %+v", run)
		}
		if un := b.Unended(); len(un) != 1 || un[0].Account != acct || un[0].Kind != KindWatch {
			t.Fatalf("unended: %+v", un)
		}
		w.Wait(WaitNetwork)
		if told := got.last(); len(told) != 1 || told[0].Kind != KindWatch || told[0].Waiting != WaitNetwork {
			t.Fatalf("waiting watch: %+v", told)
		}
		if run := b.Running(); len(run) != 1 || run[0].Kind != KindWatch {
			t.Fatalf("a waiting watch is not running work: %+v", run)
		}
		w.Resume()
		if told := got.last(); len(told) != 0 {
			t.Fatalf("resumed watch listed: %+v", told)
		}
		w.End("", 0, 0)
	}) {
		return
	}
	if !t.Run("after a minute the rate is per minute", func(t *testing.T) {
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
		p.End("", 0, 0)
	}) {
		return
	}
	t.Run("two tells at once arrive in order, the last told is the newest", func(t *testing.T) {
		var mu sync.Mutex
		var last []Work
		armed, first := false, false
		hold := make(chan struct{})
		var once sync.Once
		release := func() { once.Do(func() { close(hold) }) }
		t.Cleanup(release)
		nb := New(time.Now, func(_ model.AccountID, w []Work) {
			mu.Lock()
			held := armed && !first
			if held {
				first = true
			}
			mu.Unlock()
			if held {
				// The first tell is slow on its way (a busy broadcast).
				wait.Recv(t, "the held tell released", hold)
			}
			mu.Lock()
			last = w
			mu.Unlock()
		}, nil)
		p := nb.Start("a3", KindSync, 0)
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
		wait.Until(t, "the resume's tell waiting its turn", func() bool { return nb.tellsWaiting.Load() == 1 })
		release()
		wait.Returns(t, "both tells done", wg.Wait)
		mu.Lock()
		defer mu.Unlock()
		if len(last) != 1 || last[0].Waiting != "" {
			t.Errorf("last told %+v, want the sync no longer waiting", last)
		}
	})
}
