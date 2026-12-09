// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"sync"

	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/store"
)

// uploadLane runs a queue run's uploads (a sent copy filed in Sent, a draft saved to Drafts) one
// after another on a runner and a connection of their own, while the run goes on with the other
// changes: a large upload holds no mark, move or other change behind it. A later change to a
// message whose upload is in the lane waits for the next run.
type uploadLane struct {
	r *runner

	mu      sync.Mutex
	queue   []store.PendingAction
	busy    bool
	done    chan struct{}
	stopped bool
	refusal error
	err     error
}

// uploads are the changes the lane takes: the sent copy filed in Sent, the largest upload a send
// makes. A draft saved stays in the run, in order with the changes to it.
func uploads(k model.ActionKind) bool {
	return k == model.ActionFileSent
}

// toLane hands p to the run's lane when it is an upload and the lane may take it (no folder
// change waits in the queue, whose paths the lane's runner would not follow, and no later change
// to its message); true when it did.
func (r *runner) toLane(p store.PendingAction, queue []store.PendingAction) bool {
	if r.lane == nil || !uploads(p.Action.Kind) || r.blocked[p.Action.Target()] {
		return false
	}
	for _, q := range queue {
		// A folder change, or a later change to the same message (which the upload settles with),
		// keeps the upload in the run, in order.
		if q.Action.IsFolderChange() || q.ID > p.ID && q.Action.Target() == p.Action.Target() {
			return false
		}
	}
	if r.inLane == nil {
		r.inLane = map[int64]bool{}
	}
	r.inLane[p.ID] = true
	if r.laneTargets == nil {
		r.laneTargets = map[model.MessageID]bool{}
	}
	r.laneTargets[p.Action.Target()] = true
	r.lane.add(p)
	return true
}

func (l *uploadLane) add(p store.PendingAction) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.stopped {
		return
	}
	l.queue = append(l.queue, p)
	if !l.busy {
		l.busy = true
		l.done = make(chan struct{})
		go l.work()
	}
}

func (l *uploadLane) work() {
	for {
		l.mu.Lock()
		if len(l.queue) == 0 || l.stopped {
			l.queue, l.busy = nil, false
			close(l.done)
			l.mu.Unlock()
			l.r.giveBack(nil)
			return
		}
		p := l.queue[0]
		l.queue = l.queue[1:]
		l.mu.Unlock()
		refusal, err := l.r.run([]store.PendingAction{p})
		l.r.giveBack(err)
		l.mu.Lock()
		if l.refusal == nil {
			l.refusal = refusal
		}
		if err != nil {
			// What follows would fail the same way: it waits for the next run.
			l.err, l.stopped = err, true
		}
		l.mu.Unlock()
	}
}

// idle is closed once the lane has nothing left; nil when it has nothing now.
func (l *uploadLane) idle() <-chan struct{} {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.busy {
		return nil
	}
	return l.done
}

// stop runs nothing more the lane holds (the run ended), and waits for the upload under way.
func (l *uploadLane) stop() {
	if l == nil {
		return
	}
	l.mu.Lock()
	l.stopped = true
	done := l.done
	busy := l.busy
	l.mu.Unlock()
	if busy {
		<-done
	}
}

// result is the lane's first refusal, or the error that stopped it.
func (l *uploadLane) result() (error, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.refusal, l.err
}

// takeConnection borrows the connection the next change runs on, when the run borrows per change.
func (r *runner) takeConnection() (fresh bool, err error) {
	if o, ok := r.ops.(*imapOps); ok {
		return o.take()
	}
	return false, nil
}

// borrows is whether the run borrows a connection per change.
func (r *runner) borrows() bool {
	o, ok := r.ops.(*imapOps)
	return ok && o.borrow != nil
}

// giveBack gives the run's connection back, when it borrows per change.
func (r *runner) giveBack(err error) {
	if o, ok := r.ops.(*imapOps); ok {
		o.give(err)
	}
}
