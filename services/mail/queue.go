// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"time"

	"github.com/outwright/outwright-engine/adapters/imap"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/accounts"
	"github.com/outwright/outwright-engine/store"
)

// maxAttempts is how many runs a change waits for its message to be found before it is given up.
const maxAttempts = 5

// codeNotFound is the code a run that did not find a change's message records.
const codeNotFound = "not_found"

// ErrNoSyncer is a queue run for an account no syncer serves.
var ErrNoSyncer = errors.New("mail: no syncer for the account")

// Syncers is where the queue finds an account's syncer.
type Syncers interface {
	Syncer(model.AccountID) (mailSyncer, bool)
}

// SyncerMap is Syncers held in a map.
type SyncerMap map[model.AccountID]mailSyncer

// Syncer is the account's syncer.
func (m SyncerMap) Syncer(id model.AccountID) (mailSyncer, bool) {
	s, ok := m[id]
	return s, ok
}

// Queue is the owner's changes on their way to the servers, the outbox among them. A change is
// made in the store at once and replayed to the server in order; each step is safe to take twice.
type Queue struct {
	Store   *store.Store
	Syncers Syncers
	// Changed, when set, is told the account of every change queued, so its queue runs soon.
	Changed func(model.AccountID)
	// Mail, when set, is told what each change did to the folders' mail here.
	Mail func(model.AccountID, Change)
}

// Do makes the change in the store at once and queues it; its place in the queue, 0 when there
// was nothing to do (a move to the folder the message is in).
func (q *Queue) Do(ctx context.Context, a model.Action) (int64, error) {
	ctx = ownersOwn(ctx)
	row, err := q.Store.Message(ctx, a.Target())
	if err != nil {
		return 0, storeErr(err)
	}
	// Its thread as it stands now, before the change may take the message away.
	threads, err := q.Store.ThreadsLeaving(ctx, []model.MessageID{row.ID})
	if err != nil {
		return 0, storeErr(err)
	}
	id, err := q.Store.Enqueue(ctx, a)
	if err != nil {
		return 0, storeErr(err)
	}
	if id == 0 {
		return 0, nil
	}
	if q.Mail != nil {
		// Written: told even when the caller's ctx ends now.
		q.tellEffect(context.WithoutCancel(ctx), row, threads)
	}
	if q.Changed != nil {
		q.Changed(row.Account)
	}
	return id, nil
}

// Op is the changes a call makes to one message, in order.
type Op struct{ Actions []model.Action }

// Outcome is what came of an Op: nil, or why it was not made.
type Outcome struct{ Err error }

// DoAll makes the changes of every op in the store at once and queues them, all in one
// transaction of the owner's, and answers each op's outcome in order. An op whose message is not
// held is not made (ErrNoSuchMessage); when one of the others is refused, each op is made on its
// own instead (Do), so the outcomes say which.
func (q *Queue) DoAll(ctx context.Context, ops []Op) ([]Outcome, error) {
	ctx = ownersOwn(ctx)
	out := make([]Outcome, len(ops))
	var targets []model.MessageID
	for _, op := range ops {
		for _, a := range op.Actions {
			targets = append(targets, a.Target())
		}
	}
	before, err := q.Store.PlacesOf(ctx, targets)
	if err != nil {
		return nil, storeErr(err)
	}
	var actions []model.Action
	var made []model.MessageID
	for i, op := range ops {
		if slices.ContainsFunc(op.Actions, func(a model.Action) bool { _, held := before[a.Target()]; return !held }) {
			out[i].Err = storeErr(store.ErrNoSuchMessage)
			continue
		}
		actions = append(actions, op.Actions...)
		for _, a := range op.Actions {
			made = append(made, a.Target())
		}
	}
	if len(actions) == 0 {
		return out, nil
	}
	// Their threads as they stand now, before the changes may take the messages away.
	threads, err := q.Store.ThreadsLeaving(ctx, made)
	if err != nil {
		return nil, storeErr(err)
	}
	if _, err := q.Store.EnqueueAll(ctx, actions); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		for i, op := range ops {
			if out[i].Err != nil {
				continue
			}
			for _, a := range op.Actions {
				if _, err := q.Do(ctx, a); err != nil {
					out[i].Err = err
					break
				}
			}
		}
		return out, nil
	}
	// Written: told and cued even when the caller's ctx ends now.
	q.tellAll(context.WithoutCancel(ctx), before, made, threads)
	return out, nil
}

// doInGroups makes the changes in the store and queues them in groups (store.EnqueueGroups), the
// rest of a change to many messages, each group told as it lands.
func (q *Queue) doInGroups(ctx context.Context, actions []model.Action) error {
	if len(actions) == 0 {
		return nil
	}
	targets := make([]model.MessageID, len(actions))
	for i, a := range actions {
		targets[i] = a.Target()
	}
	before, err := q.Store.PlacesOf(ctx, targets)
	if err != nil {
		return storeErr(err)
	}
	threads, err := q.Store.ThreadsLeaving(ctx, targets)
	if err != nil {
		return storeErr(err)
	}
	// Each group written is told and cued even when ctx ends now.
	told := context.WithoutCancel(ctx)
	_, err = q.Store.EnqueueGroups(ctx, actions, func(from, to int) {
		q.tellAll(told, before, targets[from:to], threads)
	})
	return storeErr(err)
}

// tellAll tells what changes did here to the messages ids, which were where before says (gone from
// their folders, moved to others, or changed in place), a folder's at once, and cues the queues of
// their accounts; when where they are now cannot be read, the queues are cued all the same.
func (q *Queue) tellAll(ctx context.Context, before map[model.MessageID]store.Placed, ids []model.MessageID, threads []model.MessageID) {
	after, err := q.Store.PlacesOf(ctx, ids)
	if err != nil {
		if q.Changed != nil {
			var accounts []model.AccountID
			for _, id := range ids {
				if b, was := before[id]; was && !slices.Contains(accounts, b.Account) {
					accounts = append(accounts, b.Account)
				}
			}
			for _, a := range accounts {
				q.Changed(a)
			}
		}
		return
	}
	type place struct {
		account model.AccountID
		folder  model.FolderID
	}
	removed, added, changed := map[place][]model.MessageID{}, map[place][]model.MessageID{}, map[place][]model.MessageID{}
	var accounts []model.AccountID
	seen := map[model.MessageID]bool{}
	for _, id := range ids {
		b, was := before[id]
		if !was || seen[id] {
			continue
		}
		seen[id] = true
		from := place{b.Account, b.Folder}
		if !slices.Contains(accounts, b.Account) {
			accounts = append(accounts, b.Account)
		}
		switch a, held := after[id]; {
		case !held:
			removed[from] = append(removed[from], id)
		case a.Folder != b.Folder:
			removed[from] = append(removed[from], id)
			to := place{a.Account, a.Folder}
			added[to] = append(added[to], id)
		default:
			changed[from] = append(changed[from], id)
		}
	}
	if q.Mail != nil {
		for at, gone := range removed {
			q.Mail(at.account, Change{Folder: at.folder, Removed: gone, Threads: threads})
		}
		for at, came := range added {
			q.Mail(at.account, Change{Folder: at.folder, Added: came})
		}
		for at, ids := range changed {
			q.Mail(at.account, Change{Folder: at.folder, Changed: ids})
		}
	}
	if q.Changed != nil {
		for _, a := range accounts {
			q.Changed(a)
		}
	}
}

// tellEffect tells what a change did here to the message that was before: gone from its folder
// (deleted for good), moved to another (removed there, added in the other), or changed in place.
func (q *Queue) tellEffect(ctx context.Context, before model.MessageRow, threads []model.MessageID) {
	id := []model.MessageID{before.ID}
	after, err := q.Store.Message(ctx, before.ID)
	switch {
	case errors.Is(err, store.ErrNoSuchMessage):
		q.Mail(before.Account, Change{Folder: before.Folder, Removed: id, Threads: threads})
	case err != nil:
		return
	case after.Folder != before.Folder:
		q.Mail(before.Account, Change{Folder: before.Folder, Removed: id, Threads: threads})
		q.Mail(before.Account, Change{Folder: after.Folder, Added: id})
	default:
		q.Mail(before.Account, Change{Folder: before.Folder, Changed: id})
	}
}

// Run replays the account's queue in order.
func (q *Queue) Run(ctx context.Context, account model.AccountID) error {
	s, ok := q.Syncers.Syncer(account)
	if !ok {
		return ErrNoSyncer
	}
	return s.RunActions(ctx)
}

// RunActions sends the queued changes in order. A change the server refused stays queued (with any
// later change to the same message) unless no try would mend it, and its error is returned once
// the rest are done. Nothing queued opens no connection. The queue borrows a connection per change,
// and a copy uploaded to Sent goes up on a connection of its own beside the other changes
// (uploadLane), so a large one holds none of them up. A send runs outside the account's turn and
// holds no IMAP connection (sendApart): SMTP taking a large message holds up no change queued
// meanwhile, which the next run (or a sync) sends at once; what the send queued in turn (filing it
// in Sent) and the draft's later changes go in the turn after it.
func (s *Syncer) RunActions(ctx context.Context) error {
	var refusals error
	// tried are the sends this run took out of the turn: each is tried once a run.
	tried := map[int64]bool{}
	for round := 0; ; round++ {
		var sends []store.PendingAction
		refusal, err := s.runInTurn(ctx, round < maxApartRounds, tried, &sends)
		refusals = cmp.Or(refusals, refusal)
		if err != nil || len(sends) == 0 {
			if err != nil {
				return err
			}
			return refusals
		}
		for _, p := range sends {
			tried[p.ID] = true
		}
		refusal, err = s.sendApart(ctx, sends)
		if err != nil {
			return err
		}
		refusals = cmp.Or(refusals, refusal)
	}
}

// maxApartRounds bounds a run's rounds of sends outside the turn: sends queued while the run sends
// others go in the next round, and past this many the rest go in the turn, as before.
const maxApartRounds = 8

// runInTurn runs the account's queue in its turn: the first refusal, or an error that ended it.
// With apart, the sends met are claimed and put in sends, to go outside the turn.
func (s *Syncer) runInTurn(ctx context.Context, apart bool, tried map[int64]bool, sends *[]store.PendingAction) (refusal, err error) {
	err = s.exclusive(queueTurn(ctx), func(ctx context.Context) error {
		pending, err := s.store.Pending(ctx, s.Account().ID, 1)
		if err != nil {
			return storeErr(err)
		}
		if len(pending) == 0 {
			return nil
		}
		if left, err := s.store.JMAPFolders(ctx, s.Account().ID); err != nil {
			return storeErr(err)
		} else if len(left) > 0 {
			// The queued changes' uids are IMAP's once the folders are (leaveJMAP). The run holds the
			// turn: its connections are borrowed as such (inHeldTurn, Broker.roomFor).
			if err := s.inHeldTurn(ctx, RoleQueue, func(ctx context.Context, c *imap.Client) error { return s.leaveJMAP(ctx, c) }); err != nil {
				return err
			}
		}
		s.mu.Lock()
		opened := s.generation
		s.mu.Unlock()
		mayContinue := func() bool { return s.isCurrent(opened) }
		var lanes []*runner
		refusal, err = runPending(ctx, s.store, s.Account().ID, func() (*runner, error) {
			r, err := s.newRunner(ctx, nil, mayContinue)
			if err != nil {
				return nil, err
			}
			lane, err := s.newRunner(ctx, nil, mayContinue)
			if err != nil {
				return nil, err
			}
			r.lane = &uploadLane{r: lane}
			if apart {
				r.apart = sends
			}
			r.tried = tried
			lanes = append(lanes, r, lane)
			return r, nil
		})
		for _, r := range lanes {
			r.giveBack(err)
		}
		return err
	})
	if err != nil {
		s.unclaim(*sends)
		*sends = nil
		return nil, err
	}
	return refusal, nil
}

// sendApart sends what a run in the turn claimed, outside the turn and on no IMAP connection, one
// after another in order: the first refusal, or an error that ended them. Each is let go once done.
func (s *Syncer) sendApart(ctx context.Context, sends []store.PendingAction) (refusal, err error) {
	defer s.unclaim(sends)
	s.mu.Lock()
	opened := s.generation
	s.mu.Unlock()
	r, err := s.newRunner(ctx, nil, func() bool { return s.isCurrent(opened) })
	if err != nil {
		return nil, err
	}
	r.ownClaims = map[int64]bool{}
	for _, p := range sends {
		r.ownClaims[p.ID] = true
	}
	refusal, err = r.run(sends)
	r.giveBack(err)
	if err != nil {
		return nil, err
	}
	return refused(refusal), nil
}

// unclaim lets go of the sends a run claimed.
func (s *Syncer) unclaim(sends []store.PendingAction) {
	for _, p := range sends {
		s.lock.Unclaim(p.ID)
	}
}

// runQueue runs the account's queue on c, sends left out (SMTP never runs in a sync's turn nor on
// its connection): the first refusal, whether a send was left for the queue's own run (RunActions),
// or an error that ended the run.
func (s *Syncer) runQueue(ctx context.Context, c *imap.Client) (refusal error, sendsLeft bool, err error) {
	s.mu.Lock()
	opened := s.generation
	s.mu.Unlock()
	var run *runner
	refusal, err = runPending(ctx, s.store, s.Account().ID, func() (*runner, error) {
		r, err := s.newRunner(ctx, c, func() bool { return s.isCurrent(opened) })
		if err != nil {
			return nil, err
		}
		r.noSends = true
		run = r
		return r, nil
	})
	return refusal, run != nil && run.sendsLeft, err
}

// queueRefusal is a queued change the server refused, returned by a folder's sync once the folder
// is synced: the sync itself went through (errors.As finds it, and the error inside it).
type queueRefusal struct{ err error }

func (r *queueRefusal) Error() string { return r.err.Error() }
func (r *queueRefusal) Unwrap() error { return r.err }

// refused marks err, a refusal, as one; nil stays nil. A throttled answer is no refusal: the
// change is tried again, and the server is asked nothing more now.
func refused(err error) error {
	if err == nil || asksToWait(err) {
		return err
	}
	return &queueRefusal{err}
}

// runPending runs the account's queue on the runner open makes (only when something is queued):
// the first refusal, or an error that ended the run.
func runPending(ctx context.Context, st *store.Store, account model.AccountID, open func() (*runner, error)) (refusal error, err error) {
	pending, err := st.Pending(ctx, account, maxPending)
	if err != nil || len(pending) == 0 {
		return nil, storeErr(err)
	}
	r, err := open()
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			// Whatever ended the run, the lane runs nothing more and its upload under way ends
			// before the run's connections are given back.
			r.lane.stop()
		}
	}()
	first, err := r.run(pending)
	if err != nil {
		return nil, err
	}
	// What those changes queued in turn (filing a sent message) goes in the same run.
	last := pending[len(pending)-1].ID
	after, err := st.Pending(ctx, account, maxPending)
	if err != nil {
		return nil, storeErr(err)
	}
	var followUps []store.PendingAction
	for _, p := range after {
		if p.ID > last {
			followUps = append(followUps, p)
		}
	}
	var second error
	if len(followUps) > 0 {
		if second, err = r.run(followUps); err != nil {
			return nil, err
		}
		last = followUps[len(followUps)-1].ID
	}
	// While an upload goes up beside it, what is queued meanwhile is sent at once.
	third, err := r.whileUploading(ctx, st, account, last)
	if err != nil {
		return nil, err
	}
	return refused(cmp.Or(first, second, third)), nil
}

// queueLanePoll is how often a run waiting for its upload looks for changes queued meanwhile: a
// change the owner makes during a large send reaches the server within it.
const queueLanePoll = 100 * time.Millisecond

// whileUploading waits for the run's upload lane, sending what is queued after last meanwhile;
// the first refusal among them and the lane's, or an error that ended the run.
func (r *runner) whileUploading(ctx context.Context, st *store.Store, account model.AccountID, last int64) (refusal error, err error) {
	if r.lane == nil {
		return nil, nil
	}
	for {
		r.giveBack(nil)
		idle := r.lane.idle()
		if idle == nil && len(r.afterLane) > 0 {
			// The changes that waited for an upload go now, in order.
			if ref, _ := r.lane.result(); ref != nil {
				refusal = cmp.Or(refusal, ref)
			}
			waited := r.afterLane
			r.afterLane, r.laneTargets = nil, nil
			ref, err := r.run(waited)
			if err != nil {
				r.lane.stop()
				return nil, err
			}
			refusal = cmp.Or(refusal, ref)
			continue
		}
		if idle == nil {
			break
		}
		select {
		case <-idle:
			continue
		case <-ctx.Done():
			r.lane.stop()
			<-idle
			return nil, &SyncError{Kind: KindCancelled, Err: ctx.Err()}
		case <-time.After(queueLanePoll):
		}
		after, err := st.Pending(ctx, account, maxPending)
		if err != nil {
			r.lane.stop()
			return nil, storeErr(err)
		}
		var more []store.PendingAction
		for _, p := range after {
			if p.ID > last {
				more = append(more, p)
			}
		}
		if len(more) == 0 {
			continue
		}
		last = more[len(more)-1].ID
		ref, err := r.run(more)
		if err != nil {
			r.lane.stop()
			return nil, err
		}
		refusal = cmp.Or(refusal, ref)
	}
	ref, err := r.lane.result()
	if err != nil {
		return nil, err
	}
	return cmp.Or(refusal, ref), nil
}

// queueHost is what a run of the queue needs of the syncer it runs for, whatever its protocol.
type queueHost struct {
	// lock is the account's turn, whose claims say which sends are under way outside it.
	lock        *accounts.Lock
	store       *store.Store
	accounts    *accounts.Service
	protections *Protections
	journal     Journal
	changes     func(Change)
	folders     func(added, changed, removed []model.FolderID)
	// afterSubmission, afterTaken and sentWait are the test hooks of Syncer's fields of the same
	// name.
	afterSubmission func() error
	afterTaken      func()
	sentWait        func(time.Duration) <-chan time.Time
}

// tell passes a change on, when there is one and someone to tell.
func (h *queueHost) tell(c Change) {
	if h.changes != nil && !c.empty() {
		h.changes(c)
	}
}

func (s *Syncer) host() *queueHost {
	return &queueHost{lock: s.lock, store: s.store, accounts: s.accounts, protections: s.protections, journal: s.journal,
		changes: s.changes, folders: s.folders, afterSubmission: s.afterSubmission, afterTaken: s.afterTaken,
		sentWait: s.sentWait}
}

// runner sends one account's queued changes to its server, oldest first, through ops. A change is
// completed only once the server has confirmed it, or there is nothing left to do (a move whose
// message already left its folder).
type runner struct {
	s       *queueHost
	ctx     context.Context
	ops     serverOps
	account model.Account
	// now is when the run started, in whole seconds as a Date header carries it, so a sent
	// copy's row is dated as its header (#109).
	now         time.Time
	folders     []model.Folder
	mayContinue func() bool

	blocked map[model.MessageID]bool
	// refusedSend is the first message the server refused for good in this run.
	refusedSend error
	// sendCode is the refusal of the send just run, for the journal.
	sendCode string
	// unsent: the send just run had no draft to send, so nothing is noted.
	unsent bool
	// abandoned is a change given up in this run because its message was never found.
	abandoned error
	// stopped: this runner's syncer was replaced; nothing more is sent.
	stopped bool
	// waiting: the change just run waits for a later run, quietly (a draft not yet protectable).
	waiting bool
	queue   []store.PendingAction
	// stuck are folders whose folder change waits, and what acts in them waits with it;
	// deletedPaths the server's folders a delete took in this run.
	stuck        map[model.FolderID]bool
	deletedPaths map[string]bool
	// givenUpIn are folders a change to mail in them was given up in this run: their message may
	// still be there, so they are not deleted.
	givenUpIn map[model.FolderID]bool
	// lane, when set, takes the run's uploads (uploadLane).
	lane *uploadLane
	// inLane are the changes handed to the lane, not run here.
	inLane map[int64]bool
	// fresh: the connection the change runs on was opened for it.
	fresh bool
	// laneTargets are the messages whose upload is in the lane; afterLane the changes to them that
	// came after it, run once the lane is done.
	laneTargets map[model.MessageID]bool
	afterLane   []store.PendingAction
	// folderHeld: a folder change waits in this run, and every later one of the account waits
	// behind it; unmade are the paths of folders made here whose create the server refused, under
	// which a later change is refused too.
	folderHeld bool
	unmade     []string
	// apart, when set, takes the run's sends instead of running them (RunActions sends them
	// outside the account's turn): each is claimed (accounts.Lock.Claim) and noted there.
	apart *[]store.PendingAction
	// noSends: the run sends nothing (a sync's run of the queue, on the sync's connection and in
	// its turn); the sends wait for the queue's own run.
	noSends bool
	// ownClaims are the sends this runner was handed, claimed for it.
	ownClaims map[int64]bool
	// tried are sends tried already in this run of the queue (RunActions): they wait for the next.
	tried map[int64]bool
	// sendsLeft: a run that sends nothing (noSends) met a send.
	sendsLeft bool
}

// newRunner is a runner of the account's queue on c, or, for nil, on a connection borrowed per
// change by work holding the account's turn (RunActions): served first, it never waits on work that
// waits for the turn (Broker.roomFor).
func (s *Syncer) newRunner(ctx context.Context, c *imap.Client, mayContinue func() bool) (*runner, error) {
	r, err := newRunner(ctx, s.host(), s.Account(), s.now(), mayContinue)
	if err != nil {
		return nil, err
	}
	// A folder still numbered by JMAP (too large to renumber, leaveJMAP) has no uid the server
	// knows: what acts in it waits.
	left, err := s.store.JMAPFolders(ctx, s.Account().ID)
	if err != nil {
		return nil, storeErr(err)
	}
	for _, f := range left {
		if r.stuck == nil {
			r.stuck = map[model.FolderID]bool{}
		}
		r.stuck[f] = true
	}
	o := newIMAPOps(r, c)
	if c == nil {
		o.borrow = func() (*Lease, error) {
			b := s.brokerNow()
			if b == nil {
				return nil, closedErr()
			}
			return b.borrow(ctx, RoleQueue, "", holdsTurn)
		}
	}
	r.ops = o
	return r, nil
}

// newRunner is a runner of the account's queue without its server operations yet (ops).
func newRunner(ctx context.Context, h *queueHost, a model.Account, now time.Time, mayContinue func() bool) (*runner, error) {
	folders, err := h.store.Folders(ctx, a.ID)
	if err != nil {
		return nil, storeErr(err)
	}
	return &runner{
		s: h, ctx: ctx, account: a, now: now.Truncate(time.Second), folders: folders, mayContinue: mayContinue,
		blocked: map[model.MessageID]bool{},
	}, nil
}

// run runs queue in order. A broken connection ends it at once (returned as err); any other
// failure leaves that change, and every later one for the same message, queued, and the first such
// failure is returned as the refusal.
func (r *runner) run(queue []store.PendingAction) (refusal error, err error) {
	r.queue = queue
	r.rewind(queue)
	st := r.s.store
	for _, p := range queue {
		if r.inLane[p.ID] {
			continue
		}
		if r.toLane(p, queue) {
			continue
		}
		if r.laneTargets[p.Action.Target()] {
			r.afterLane = append(r.afterLane, p)
			continue
		}
		if p.Action.Kind == model.ActionSend {
			if r.blocked[p.Action.Target()] || r.waitsOnStuckFolder(p) {
				continue
			}
			if !r.sendsHere(p) {
				// Sent elsewhere (outside the turn, or by another): what follows for the draft waits.
				r.blocked[p.Action.Target()] = true
				continue
			}
			// SMTP takes the message: no IMAP connection is held meanwhile.
			r.giveBack(nil)
		} else if r.fresh, err = r.takeConnection(); err != nil {
			return nil, err
		}
		if p.Action.IsFolderChange() {
			ref, err := r.runFolderChange(p)
			if err != nil {
				r.giveBack(err)
				return nil, err
			}
			if refusal == nil {
				refusal = ref
			}
			continue
		}
		target := p.Action.Target()
		if r.blocked[target] || r.waitsOnStuckFolder(p) {
			continue
		}
		r.sendCode, r.waiting, r.unsent = "", false, false
		done, err := r.perform(p)
		if p.Action.Kind != model.ActionSend && breaks(err) && !r.fresh && r.borrows() {
			// A kept connection the server let go while unused: the change once more, on another.
			r.giveBack(err)
			if r.fresh, err = r.takeConnection(); err == nil {
				done, err = r.perform(p)
			}
		}
		if err == nil {
			r.noteSend(p, done)
			switch {
			case done:
				err = storeErr(st.Complete(r.ctx, p.ID))
			case r.stopped, r.waiting:
				r.blocked[target] = true
			default:
				err = r.missed(p)
			}
		} else {
			r.noteFailedSend(p, err)
		}
		if err == nil {
			continue
		}
		// A sign-in gone stops the run with the change left queued: it goes once the owner signs in.
		if stops(err) {
			r.giveBack(err)
			return nil, err
		}
		se := asSync(err)
		if refusesSend(p, err) {
			if err := st.RefuseSend(r.ctx, p.ID, target, failedSend(err)); err != nil {
				return nil, storeErr(err)
			}
			if r.refusedSend == nil {
				r.refusedSend = se
			}
			continue
		}
		if refusal == nil {
			refusal = err
		}
		r.blocked[target] = true
		// Anything else stays queued, tried again on the next run (ActionRunner.run); a report's
		// tries are counted reportTryGap apart, as its giving up goes by them.
		var ferr error
		if p.Action.Report != "" {
			_, ferr = st.NoteSpacedTry(r.ctx, p.ID, r.now, reportTryGap, se.Code())
		} else {
			_, ferr = st.Fail(r.ctx, p.ID, se.Code())
		}
		if ferr != nil && !errors.Is(ferr, store.ErrNoSuchAction) {
			return nil, storeErr(ferr)
		}
		if err := r.forgetModSeq(p); err != nil {
			return nil, err
		}
	}
	switch {
	case refusal != nil:
		return refusal, nil
	case r.refusedSend != nil:
		return r.refusedSend, nil
	}
	return r.abandoned, nil
}

// sendsHere is whether the run sends p itself now: not when another has it under way outside the
// turn, nor in a run that sends nothing; a run that sends apart claims it and hands it on.
func (r *runner) sendsHere(p store.PendingAction) bool {
	if r.ownClaims[p.ID] {
		return true
	}
	lock := r.s.lock
	if r.noSends {
		r.sendsLeft = true
		return false
	}
	if lock != nil && lock.Claimed(p.ID) || r.tried[p.ID] {
		return false
	}
	if r.apart != nil {
		if lock == nil || lock.Claim(p.ID) {
			*r.apart = append(*r.apart, p)
		}
		return false
	}
	return true
}

// stops is whether a change's failure stops the run, the change left queued.
func stops(err error) bool {
	return breaks(err) || errors.Is(err, ErrCancelled) || errors.Is(err, errStopped) || errors.Is(err, ErrNeedsSignIn)
}

// refusesSend is whether p is a send its failure refuses for good, as a server's refusal is: no
// try would mend it, so the draft stays, marked with why, until the owner sends it again.
func refusesSend(p store.PendingAction, err error) bool {
	return p.Action.Kind == model.ActionSend && !stops(err) && !asSync(err).Retryable()
}

// failedSend is why a send that failed for good is not sent.
func failedSend(err error) model.SendRefusal {
	if errors.Is(err, errDraftUnreadable) {
		return model.DraftUnreadable
	}
	return model.MessageRefused
}

// missed is a change whose message was not found on the server this time. It is done when the
// message is gone here too, given up (and said) after maxAttempts runs, else left for the next run.
func (r *runner) missed(p store.PendingAction) error {
	st := r.s.store
	target := p.Action.Target()
	if _, ok, err := r.row(target); err != nil {
		return err
	} else if !ok {
		return storeErr(st.Complete(r.ctx, p.ID))
	}
	attempts, err := st.Fail(r.ctx, p.ID, codeNotFound)
	if err != nil {
		return storeErr(err)
	}
	if attempts >= maxAttempts {
		if err := r.forgetModSeq(p); err != nil {
			return err
		}
		if err := st.Complete(r.ctx, p.ID); err != nil {
			return storeErr(err)
		}
		// Its message may still be in that folder on the server: a delete of the folder is refused.
		if p.SourceFolder != 0 {
			if r.givenUpIn == nil {
				r.givenUpIn = map[model.FolderID]bool{}
			}
			r.givenUpIn[p.SourceFolder] = true
		}
		if r.abandoned == nil {
			r.abandoned = &SyncError{Kind: KindActionAbandoned}
		}
		return nil
	}
	r.blocked[target] = true
	return nil
}

// perform takes one change to the server; true when it is done with.
func (r *runner) perform(p store.PendingAction) (bool, error) {
	a := p.Action
	switch a.Kind {
	case model.ActionSetRead, model.ActionSetFlagged:
		return r.ops.setFlag(p, a.Message, a.Kind, a.On)
	case model.ActionMove:
		to, ok := r.folderOfKind(a.ToKind)
		if !ok {
			return true, nil
		}
		return r.move(a.Message, to, p)
	case model.ActionMoveTo:
		to, ok := r.folderByID(a.ToFolder)
		if !ok {
			return true, nil
		}
		return r.move(a.Message, to, p)
	case model.ActionDelete:
		return r.delete(a.Message, p)
	case model.ActionSend:
		return r.send(a.Message, p)
	case model.ActionSaveDraft:
		return r.saveDraft(a.Message, p)
	case model.ActionFileSent:
		return r.fileSent(a.Message, p)
	}
	return true, nil
}

func (r *runner) move(id model.MessageID, to model.Folder, p store.PendingAction) (bool, error) {
	return r.ops.transfer(p, id, to)
}

// movedLater is whether a move of the message (to a folder, or to the Trash) is queued in this run
// after p: that move, not p, settles the row.
func (r *runner) movedLater(p store.PendingAction, id model.MessageID) bool {
	return slices.ContainsFunc(r.queue, func(later store.PendingAction) bool {
		k := later.Action.Kind
		return later.ID > p.ID && later.Action.Target() == id &&
			(k == model.ActionMove || k == model.ActionMoveTo || k == model.ActionDelete)
	})
}

// settleMove numbers a moved row waiting in folder, or (uid 0, the server did not say) drops it,
// which is told.
func (s *queueHost) settleMove(ctx context.Context, id model.MessageID, folder model.FolderID, uid uint32) error {
	threads, err := s.store.ThreadsLeaving(ctx, []model.MessageID{id})
	if err != nil {
		return storeErr(err)
	}
	if err := s.store.SettleMove(ctx, id, uid); err != nil {
		return storeErr(err)
	}
	if uid == 0 {
		s.tell(Change{Folder: folder, Removed: []model.MessageID{id}, Threads: threads})
	}
	return nil
}

// delete moves to Trash, or deletes for good what was in Trash.
func (r *runner) delete(id model.MessageID, p store.PendingAction) (bool, error) {
	if from, ok := r.folderByID(p.SourceFolder); ok && from.Kind == model.FolderTrash {
		return r.ops.remove(p, id)
	}
	trash, ok := r.folderOfKind(model.FolderTrash)
	if !ok {
		return true, nil
	}
	return r.move(id, trash, p)
}

// row is the message as the store holds it now; false when it is gone.
func (r *runner) row(id model.MessageID) (model.MessageRow, bool, error) {
	row, err := r.s.store.Message(r.ctx, id)
	if errors.Is(err, store.ErrNoSuchMessage) {
		return model.MessageRow{}, false, nil
	}
	if err != nil {
		return model.MessageRow{}, false, storeErr(err)
	}
	return row, true, nil
}

func (r *runner) folderOfKind(kind model.FolderKind) (model.Folder, bool) {
	i := slices.IndexFunc(r.folders, func(f model.Folder) bool { return f.Kind == kind })
	if i < 0 {
		return model.Folder{}, false
	}
	return r.folders[i], true
}

func (r *runner) folderByID(id model.FolderID) (model.Folder, bool) {
	i := slices.IndexFunc(r.folders, func(f model.Folder) bool { return f.ID == id })
	if id == 0 || i < 0 {
		return model.Folder{}, false
	}
	return r.folders[i], true
}

// forgetModSeq is for a flag change the server did not take: the row stays as the owner set it
// while the server's mod-sequence never moved, so the folder reconciles in full next time and
// takes the server's flags back.
func (r *runner) forgetModSeq(p store.PendingAction) error {
	if p.Action.Kind != model.ActionSetRead && p.Action.Kind != model.ActionSetFlagged {
		return nil
	}
	return storeErr(r.s.store.ForgetHighestModSeq(r.ctx, p.Action.Target()))
}
