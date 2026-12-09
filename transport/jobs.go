// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package transport

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"time"

	acp "github.com/coder/acp-go-sdk"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/protocol"
)

// JobState and Snapshot are the protocol's: a client reads them as the daemon writes them.
type (
	JobState = protocol.JobState
	Snapshot = protocol.JobSnapshot
)

// The job states.
const (
	StateRunning   = protocol.JobRunning
	StateWaiting   = protocol.JobWaiting
	StateDone      = protocol.JobDone
	StateFailed    = protocol.JobFailed
	StateDeclined  = protocol.JobDeclined
	StateCancelled = protocol.JobCancelled
)

const (
	// keepFinished is how long a finished job stays in the table for daemon.jobs and replay.
	keepFinished = 10 * time.Minute
	// maxFinished is how many finished jobs the table holds at most.
	maxFinished = 200
	// maxReplay is how many events a job keeps for a client that attaches later.
	maxReplay = 256
)

// watcher is one session a job's events go to.
type watcher struct {
	c       *conn
	session acp.SessionId
	// alive stops the alive events of the prompt watching (keepAlive), before its terminal event.
	alive func()
}

// question is what a job waits on: the ask and where an answer arrives.
type question struct {
	ask     protocol.Ask
	answers chan protocol.Answer
}

// job is the daemon's record of one command.
type job struct {
	id, command string
	// class is the command's class, for the log of an ask.
	class protocol.Class
	// interactive is a job a client submitted: it belongs to that connection, ends with it, and
	// cannot be attached to while it runs.
	interactive  bool
	owner        *conn
	ownerSession acp.SessionId
	// expectOwner is whether the submitting client said it can put questions to the owner.
	expectOwner bool
	// byOwner is a job submitted on the owner's own connection, and chosen that it carries the
	// owner's answer to an owner_choice.
	byOwner, chosen bool
	done            chan struct{}

	mu        sync.Mutex
	state     JobState
	reason    string
	started   time.Time
	ended     time.Time
	cancel    context.CancelFunc
	cancelled bool
	log       []protocol.Event
	watchers  map[*watcher]struct{}
	pending   *question
}

func (j *job) snapshot() Snapshot {
	j.mu.Lock()
	defer j.mu.Unlock()
	s := Snapshot{ID: j.id, Command: j.command, State: j.state, Interactive: j.interactive, Started: j.started, Reason: j.reason}
	if !j.ended.IsZero() {
		e := j.ended
		s.Ended = &e
	}
	return s
}

func (j *job) finished() bool {
	select {
	case <-j.done:
		return true
	default:
		return false
	}
}

// emit records an event for replay and sends it to every watcher, in order: delivery holds the
// job's lock so an attaching client's replay and the live stream never interleave.
func (j *job) emit(e protocol.Event) { j.emitPrivate(e, nil) }

// emitPrivate is emit for an event whose private values only the submitting session sees: the
// replay and every other watcher have them hidden.
func (j *job) emitPrivate(e protocol.Event, private protocol.Secrets) {
	e.JobID = j.id
	hidden := private.Event(e)
	j.mu.Lock()
	defer j.mu.Unlock()
	j.log = append(j.log, hidden)
	if over := len(j.log) - maxReplay; over > 0 {
		j.log = slices.Delete(j.log, 0, over)
	}
	for w := range j.watchers {
		if w.alive != nil && protocol.Terminal(e) {
			w.alive()
		}
		if w.c == j.owner && w.session == j.ownerSession {
			w.c.emit(context.Background(), w.session, e)
		} else {
			w.c.emit(context.Background(), w.session, hidden)
		}
	}
}

// watch replays the job's events to a session and adds it as a watcher, with the question the
// job waits on, if any.
func (j *job) watch(ctx context.Context, c *conn, session acp.SessionId) (*watcher, *question) {
	w := &watcher{c: c, session: session, alive: aliveStop(ctx)}
	j.mu.Lock()
	defer j.mu.Unlock()
	for _, e := range j.log {
		c.emit(ctx, session, e)
	}
	if j.watchers == nil {
		j.watchers = map[*watcher]struct{}{}
	}
	j.watchers[w] = struct{}{}
	return w, j.pending
}

func (j *job) unwatch(w *watcher) {
	j.mu.Lock()
	defer j.mu.Unlock()
	delete(j.watchers, w)
}

// table is the live job table.
type table struct {
	mu   sync.Mutex
	jobs map[string]*job
	now  func() time.Time
}

func newTable() *table { return &table{jobs: map[string]*job{}, now: time.Now} }

func (t *table) add(command string, interactive bool, owner *conn) *job {
	t.mu.Lock()
	defer t.mu.Unlock()
	j := &job{id: newID(), command: command, interactive: interactive, owner: owner, done: make(chan struct{}),
		state: StateRunning, started: t.now(), cancel: func() {}}
	t.jobs[j.id] = j
	return j
}

func (t *table) get(id string) *job {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.jobs[id]
}

func (t *table) finish(j *job, state JobState) {
	now := t.now()
	j.mu.Lock()
	j.state, j.ended, j.reason, j.pending = state, now, "", nil
	j.mu.Unlock()
	close(j.done)
}

// evict drops finished jobs older than keepFinished, then the oldest beyond maxFinished.
func (t *table) evict() {
	t.mu.Lock()
	defer t.mu.Unlock()
	var finished []*job
	for id, j := range t.jobs {
		if !j.finished() {
			continue
		}
		if t.now().Sub(*j.snapshot().Ended) > keepFinished {
			delete(t.jobs, id)
			continue
		}
		finished = append(finished, j)
	}
	if over := len(finished) - maxFinished; over > 0 {
		slices.SortFunc(finished, func(a, b *job) int { return a.snapshot().Ended.Compare(*b.snapshot().Ended) })
		for _, j := range finished[:over] {
			delete(t.jobs, j.id)
		}
	}
}

func (t *table) list() []Snapshot {
	t.evict()
	t.mu.Lock()
	var out []Snapshot
	for _, j := range t.jobs {
		out = append(out, j.snapshot())
	}
	t.mu.Unlock()
	slices.SortFunc(out, func(a, b Snapshot) int { return cmp.Or(a.Started.Compare(b.Started), cmp.Compare(a.ID, b.ID)) })
	return out
}

// ownedBy is every unfinished interactive job a connection submitted.
func (t *table) ownedBy(c *conn) []*job {
	t.mu.Lock()
	defer t.mu.Unlock()
	var out []*job
	for _, j := range t.jobs {
		if j.interactive && j.owner == c && !j.finished() {
			out = append(out, j)
		}
	}
	return out
}

// submit runs a command as an interactive job of this connection and streams it to the session
// that submitted it. The job ends with the prompt: a client that goes cancels it.
func (c *conn) submit(ctx context.Context, session acp.SessionId, spec commands.Spec, req commands.Request, expectOwner bool, tracked func()) {
	s := c.s
	j := s.jobs.add(spec.Name, true, c)
	j.class = spec.Class
	j.ownerSession, j.expectOwner = session, expectOwner
	j.byOwner, j.chosen = req.Owner, req.Chosen
	w, _ := j.watch(ctx, c, session)
	defer j.unwatch(w)
	s.startJob(j, spec, req)
	// The job is in the table now, which tracks it from here (a parked one isn't running).
	tracked()
	select {
	case <-j.done:
	case <-ctx.Done():
		s.cancelJob(j)
		<-j.done
	}
}

func (s *Server) startJob(j *job, spec commands.Spec, req commands.Request) {
	ctx, cancel := context.WithCancel(context.Background())
	j.mu.Lock()
	j.cancel = cancel
	j.mu.Unlock()
	s.broadcastJob(j, jobStarted, "", "")
	go func() {
		defer cancel()
		ev, private := s.gated(ctx, j, spec, req)
		state := stateFor(ev)
		j.mu.Lock()
		// A command that finished is done, even when a cancel came while it was finishing.
		if j.cancelled && ev.Type != protocol.TypeResult {
			state = StateCancelled
		}
		j.mu.Unlock()
		j.emitPrivate(ev, private)
		s.jobs.finish(j, state)
		s.broadcastJob(j, jobEnded, string(state), "")
		s.jobs.evict()
		s.stopIfDone()
	}()
}

func stateFor(e protocol.Event) JobState {
	switch {
	case e.Type == protocol.TypeResult:
		return StateDone
	case e.Code == protocol.CodeDeclined:
		return StateDeclined
	default:
		return StateFailed
	}
}

func (s *Server) cancelJob(j *job) {
	j.mu.Lock()
	if !j.finished() {
		j.cancelled = true
	}
	cancel := j.cancel
	j.mu.Unlock()
	cancel()
}

// jobSink is a job's way to its watchers and to whoever may answer its questions.
type jobSink struct {
	s *Server
	j *job
}

func (k *jobSink) Progress(note string) {
	k.j.emit(protocol.Event{Type: protocol.TypeProgress, Note: note})
}

// Report tells every watcher of the job what it found so far (commands.Reporter), in its replay
// as a note is.
func (k *jobSink) Report(note string, payload any) {
	k.j.emit(progressEvent(note, payload))
}

// progressEvent is a progress event with note and payload; a payload that cannot be written as
// JSON leaves the note alone.
func progressEvent(note string, payload any) protocol.Event {
	e := protocol.Event{Type: protocol.TypeProgress, Note: note}
	if payload == nil {
		return e
	}
	if b, err := json.Marshal(payload); err == nil {
		e.Payload = b
	}
	return e
}

// Ask puts an ordinary question to the client that submitted the job, when it said it can put
// questions to the owner (expect_owner). One that refuses or cannot parks
// the job until a client attaches and answers, the job is cancelled, or the question times out,
// which is declined.
func (k *jobSink) Ask(ctx context.Context, q protocol.Ask) (protocol.Answer, error) {
	q.Kind = ""
	return k.s.waitForAnswer(ctx, k.j, q, "Waiting for an answer to its question", func(ctx context.Context) (protocol.Answer, error) {
		if k.j.owner == nil || !k.j.expectOwner {
			return protocol.Answer{}, errAskRefused
		}
		return k.j.owner.ask(ctx, k.j.ownerSession, q)
	})
}

// WaitOnOwner parks the job, as a question does, while the owner does something outside the
// engine (commands.OwnerWaiter); back marks it running again once the server is released.
func (k *jobSink) WaitOnOwner(ctx context.Context, reason string) (back func()) {
	j := k.j
	j.mu.Lock()
	j.state, j.reason = StateWaiting, reason
	j.mu.Unlock()
	k.s.broadcastJob(j, jobWaiting, "", reason)
	return func() {
		_ = k.s.waitReleased(ctx)
		j.mu.Lock()
		if j.state == StateWaiting && j.pending == nil {
			j.state, j.reason = StateRunning, ""
		}
		j.mu.Unlock()
		k.s.broadcastJob(j, jobResumed, "", "")
	}
}

// waitForAnswer parks a job (nil for a settings change) on a question: first is the first way to an answer
// (a Failure from it ends the wait with that failure), then any client
// that attaches may answer, until ctx ends or the ask timeout passes (declined).
func (s *Server) waitForAnswer(ctx context.Context, j *job, q protocol.Ask, reason string, first func(context.Context) (protocol.Answer, error)) (protocol.Answer, error) {
	if q.ID == "" {
		q.ID = newID()
	}
	if j != nil {
		q.JobID = j.id
	}
	pq := &question{ask: q, answers: make(chan protocol.Answer, 1)}
	if j != nil {
		j.mu.Lock()
		j.state, j.reason, j.pending = StateWaiting, reason, pq
		j.mu.Unlock()
		s.broadcastJob(j, jobWaiting, "", reason)
		j.emit(protocol.Event{Type: protocol.TypeProgress, Note: reason})
		defer func() {
			// A job answered while the server is held goes on once it is released (its store is
			// closed until then); waiting, it isn't running meanwhile.
			_ = s.waitReleased(ctx)
			j.mu.Lock()
			if j.state == StateWaiting {
				j.state, j.reason, j.pending = StateRunning, "", nil
			}
			j.mu.Unlock()
		}()
	}
	newTimer := s.askTimer
	if newTimer == nil {
		newTimer = func(d time.Duration) (<-chan time.Time, func()) {
			timer := time.NewTimer(d)
			return timer.C, func() { timer.Stop() }
		}
	}
	expired, stopTimer := newTimer(s.askTimeout)
	defer stopTimer()
	// Ending qctx withdraws the question from whoever still has it.
	qctx, withdraw := context.WithCancel(ctx)
	defer withdraw()
	failed := make(chan error, 1)
	go func() {
		a, err := first(qctx)
		var f *commands.Failure
		switch {
		case err == nil:
			pq.offer(a)
		case errors.As(err, &f):
			failed <- err
		}
	}()
	select {
	case a := <-pq.answers:
		if j != nil {
			s.broadcastJob(j, jobResumed, "", "")
		}
		return a, nil
	case err := <-failed:
		return protocol.Answer{}, err
	case <-ctx.Done():
		return protocol.Answer{}, ctx.Err()
	case <-expired:
		return protocol.Answer{}, commands.Fail(protocol.CodeDeclined, protocol.DeclinedNoAnswer)
	}
}

func (q *question) offer(a protocol.Answer) {
	select {
	case q.answers <- a:
	default:
	}
}

// Confirm puts a further question to the owner as the gate does, for a command that needs the
// owner's consent to something it learnt while running.
func (k *jobSink) Confirm(ctx context.Context, q protocol.Ask) error {
	if k.j.byOwner {
		return ownerCheck(q, true, k.j.chosen)
	}
	return k.s.confirm(ctx, k.j, q)
}
