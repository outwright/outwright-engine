// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package compose

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/activity"
	"github.com/outwright/outwright-engine/services/mail"
)

// ErrStillBusy is a suspension that closed the files while something of the engine still ran
// past its cancel (a command, or sync): it may hold a file until it ends.
var ErrStillBusy = errors.New("compose: suspended with work still running past its cancel")

// Suspend readies the engine to be suspended (iOS gives an app a moment before it does), and is
// done by ctx's deadline, when iOS ends the app's background task (an app suspended with a lock on
// its store is killed, 0xdead10cc): no command runs from now on (each waits for Resume), what runs
// (reads and jobs) gets until a reserve before the deadline, and backgroundWork at most, and is
// cancelled then (a job waiting on the owner stays), sync and the queue stop and close their
// connections, and every file lock goes:
// the stores' connections closed and the home's lock let go. What was cancelled and the files'
// closing share the reserve, each wait ending at the deadline. It returns once that is done;
// ErrStillBusy says something outlived its cancel, and the log names what. A ctx without a
// deadline gets suspendTime; one already reached still gets closeFloor. Suspending twice is
// harmless. No lock is held across its waits: a Resume meanwhile ends it at once (every wait ends at
// its cancel, the files' close ends whole), it starts again what it had stopped (the files opened
// again when they had closed) and answers nil.
func (e *Engine) Suspend(ctx context.Context) error {
	tr, err := e.beginTransit(ctx, false)
	if err != nil {
		// ctx ended while it waited for another transit to end: this did not suspend the engine.
		return errors.Join(ErrStillBusy, err)
	}
	if tr == nil {
		return nil
	}
	begun := time.Now()
	// Logged before any waiting: an app iOS kills while it suspends writes nothing after, so the log
	// shows a suspension that never ended, and the time it had.
	if deadline, ok := ctx.Deadline(); ok {
		e.log.Info("suspend", "stage", "begin", "given_ms", deadline.Sub(begun).Milliseconds())
	} else {
		e.log.Info("suspend", "stage", "begin", "given", "none")
	}
	work, final, done := suspendTimes(ctx, begun, e.closeFloor)
	defer done()
	work, unwork := stoppedBy(work, tr.stop)
	defer unwork()
	final, unfinal := stoppedBy(final, tr.stop)
	defer unfinal()
	// A return cuts the files' close short too: a connection still in use stays open (the store
	// says so), and the files are opened again, so the commands it holds are never kept to the deadline.
	closeBy := final
	stages := newStageClock(begun)
	e.server.Hold()
	// Upkeep first: it stops between two groups, before the store closes under it.
	e.haltUpkeep()
	var busy []string
	if err := e.server.WaitRunning(work); err != nil {
		e.server.CancelRunning()
		if e.server.WaitRunning(final) != nil {
			busy = append(busy, "commands")
		}
	}
	commandsMs := stages.lap()
	if tr.stopped() {
		return e.endSuspend(tr, begun, "commands", false)
	}
	// Sync paused after the commands, so none of them connects a syncer again.
	var syncRunning []syncWork
	if err := e.coordinator.Pause(work); err != nil {
		// What of sync still runs at the work's deadline, for the log.
		syncRunning = syncStillRunning(e.coordinator.Board().Unended())
		if e.coordinator.WaitDrained(final) != nil {
			busy = append(busy, "sync")
		}
	}
	syncMs := stages.lap()
	if tr.stopped() {
		return e.endSuspend(tr, begun, "sync", false)
	}
	// The reminders after sync, which may ask for them as it stops: what was asked is handed over
	// within the work's time, then the plans pause.
	_ = e.beside.SettleReminders(work)
	if err := e.beside.PauseReminders(work); err != nil && e.beside.SettleReminders(final) != nil {
		busy = append(busy, "reminders")
	}
	remindersMs := stages.lap()
	if tr.stopped() {
		return e.endSuspend(tr, begun, "reminders", false)
	}
	// The work behind the answers last: sync's notes (a look at what needs attention) start it.
	if !e.haltBehindBy(work, final) {
		busy = append(busy, "behind")
	}
	behindMs := stages.lap()
	if tr.stopped() {
		return e.endSuspend(tr, begun, "behind", false)
	}
	if e.closing != nil {
		e.closing()
	}
	closed := e.closeFiles(closeBy)
	if closed != nil {
		busy = append(busy, "stores")
	}
	storesMs := stages.lap()
	if tr.stopped() {
		return e.endSuspend(tr, begun, "stores", true)
	}
	fields := []any{"ms", time.Since(begun).Milliseconds(), "commands_ms", commandsMs, "sync_ms", syncMs,
		"reminders_ms", remindersMs, "behind_ms", behindMs, "stores_ms", storesMs}
	if syncRunning != nil {
		fields = append(fields, "sync_running", syncRunning)
	}
	if len(busy) == 0 {
		e.log.Info("suspend", fields...)
	} else {
		e.log.Warn("suspend", append(fields, "busy", strings.Join(busy, ","))...)
	}
	// A return that came as the files closed opens them again here.
	_ = e.endTransit(tr, true)
	if len(busy) == 0 {
		return nil
	}
	return errors.Join(ErrStillBusy, closed)
}

// transit is a suspension or a background refresh under way, which a return ends: stop ends at
// the return, and done closes once it has ended (the engine suspended, or started again).
type transit struct {
	stop   context.Context
	cancel context.CancelFunc
	done   chan struct{}
	// wanted is the context of the return that ended it, nil while none came; guarded by e.mu.
	wanted context.Context
	// err is how the return that ended it fared (the files opened, what was stopped started), read
	// once done is closed.
	err error
}

// stopped is whether a return has ended it.
func (t *transit) stopped() bool { return t.stop.Err() != nil }

// beginTransit waits for a suspension or background refresh under way to end, then begins one: a
// suspension (refresh false) on an engine that is not suspended, a background refresh (refresh
// true) on one that is. Nil when the engine is not in the state that needs; ctx's error when it
// ended while waiting.
func (e *Engine) beginTransit(ctx context.Context, refresh bool) (*transit, error) {
	for {
		e.mu.Lock()
		under := e.transit
		if under == nil {
			if e.suspended != refresh {
				e.mu.Unlock()
				return nil, nil
			}
			stop, cancel := context.WithCancel(context.WithoutCancel(ctx))
			tr := &transit{stop: stop, cancel: cancel, done: make(chan struct{})}
			e.transit = tr
			e.mu.Unlock()
			return tr, nil
		}
		e.mu.Unlock()
		select {
		case <-under.done:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// endTransit ends tr with the files closed (closed) or open: the engine is suspended, unless a
// return came, which starts again what was stopped, the files opened first when closed. A failure
// to open them leaves the engine suspended, as a failed Resume does, and is answered.
func (e *Engine) endTransit(tr *transit, closed bool) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	defer close(tr.done)
	defer tr.cancel()
	e.transit = nil
	e.suspended = closed
	if tr.wanted == nil {
		return nil
	}
	begun := time.Now()
	if closed {
		if err := e.openFiles(tr.wanted); err != nil {
			e.log.Warn("resume", "ms", time.Since(begun).Milliseconds(), "failed", true)
			tr.err = err
			return err
		}
	}
	err := e.restart(tr.wanted)
	tr.err = err
	e.log.Info("resume", "ms", time.Since(begun).Milliseconds(), "files_closed", closed)
	return err
}

// endSuspend ends a suspension a return stopped after stage, the files closed or not: it is
// logged, and what it had stopped starts again. Never a failure of the suspension: a failure to
// open the files again is logged, and the next Resume tries again.
func (e *Engine) endSuspend(tr *transit, begun time.Time, stage string, closed bool) error {
	e.log.Info("suspend", "ms", time.Since(begun).Milliseconds(), "ended_by", "resume", "stage", stage)
	_ = e.endTransit(tr, closed)
	return nil
}

// endRefresh ends a background refresh: with the files closed again, or, a return having come, with
// them kept open and what the suspension stopped started again.
func (e *Engine) endRefresh(ctx context.Context, tr *transit, deadline time.Time) error {
	if tr.stopped() {
		return e.endTransit(tr, false)
	}
	grace, cancel := e.closeGrace(context.WithoutCancel(ctx))
	defer cancel()
	err := errors.Join(e.remindersPlanned(ctx, deadline), e.closeFiles(grace))
	return errors.Join(err, e.endTransit(tr, true))
}

// stoppedBy is ctx ending also when stop ends; its func lets it go.
func stoppedBy(ctx, stop context.Context) (context.Context, context.CancelFunc) {
	c, cancel := context.WithCancel(ctx)
	unhook := context.AfterFunc(stop, cancel)
	return c, func() {
		unhook()
		cancel()
	}
}

// stageClock times a suspension's stages one after another.
type stageClock struct{ last time.Time }

func newStageClock(begun time.Time) *stageClock { return &stageClock{last: begun} }

// lap is the milliseconds since the last lap (or the beginning), and starts the next.
func (c *stageClock) lap() int64 {
	now := time.Now()
	ms := now.Sub(c.last).Milliseconds()
	c.last = now
	return ms
}

// syncWork is a piece of sync's work as the suspension's log names it: the account by its id and
// the kind of work.
type syncWork struct {
	Account string `json:"account"`
	Kind    string `json:"kind"`
}

// syncStillRunning is the board's unended work as the log names it, each account's kind once;
// never nil, so an empty board still shows in the log as nothing on it.
func syncStillRunning(running []activity.Running) []syncWork {
	named := []syncWork{}
	for _, r := range running {
		w := syncWork{Account: string(r.Account), Kind: string(r.Kind)}
		if !slices.Contains(named, w) {
			named = append(named, w)
		}
	}
	return named
}

// backgroundWork is the most a suspension lets what runs go on before it is cancelled and the files
// are let go: iOS may end the background task long before the time it gave, and an app suspended
// holding its store is killed (0xdead10cc). What is cut short stays queued for the next launch or
// background refresh.
const backgroundWork = 3 * time.Second

// suspendTime is a suspension's time when its ctx gives no deadline.
const suspendTime = 25 * time.Second

// closeFloor is the least a suspension keeps, past a deadline already reached, for what it
// cancelled to end and the files to close in: the app keeps a moment of its background task past
// the engine's deadline for it (EngineGrace's margin).
const closeFloor = time.Second

// suspendTimes splits a suspension's time, from begun to ctx's deadline (suspendTime without one):
// work ends a reserve before the deadline (cancelGrace, at most half the time) and at most
// backgroundWork after begun, and final at the deadline, for what was cancelled to end and the
// files to close in; final is at least closeFloor after begun, so a suspension with no time left
// still lets what ends at its cancel end.
func suspendTimes(ctx context.Context, begun time.Time, floor time.Duration) (work, final context.Context, done func()) {
	deadline, ok := ctx.Deadline()
	if !ok {
		deadline = begun.Add(suspendTime)
	}
	reserve := min(cancelGrace, max(deadline.Sub(begun), 0)/2)
	workEnds := deadline.Add(-reserve)
	if capped := begun.Add(backgroundWork); capped.Before(workEnds) {
		workEnds = capped
	}
	work, cancelWork := context.WithDeadline(ctx, workEnds)
	final, cancelFinal := context.WithDeadline(context.WithoutCancel(ctx), later(deadline, begun.Add(floor)))
	return work, final, func() {
		cancelWork()
		cancelFinal()
	}
}

// later is the later of a and b.
func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// haltBehindBy ends the work behind the answers, waiting for it until work ends and, cancelled
// then, until final ends; false when some outlived that.
func (e *Engine) haltBehindBy(work, final context.Context) bool {
	if e.behind == nil || e.behind.Halt(work) == nil || e.behind.Halt(final) == nil {
		return true
	}
	return false
}

// haltBehind ends the work behind the answers and waits for it until ctx ends and cancelGrace
// after; false when some outlived that.
func (e *Engine) haltBehind(ctx context.Context) bool {
	if e.behind == nil {
		return true
	}
	if err := e.behind.Halt(ctx); err == nil {
		return true
	}
	if e.within(e.behind.Halt) {
		return true
	}
	e.log.Warn("suspend", "behind", "still running")
	return false
}

// within is whether wait is done within cancelGrace.
func (e *Engine) within(wait func(context.Context) error) bool {
	grace, cancel := context.WithTimeout(context.Background(), cancelGrace)
	defer cancel()
	return wait(grace) == nil
}

// Resume undoes Suspend: the home's lock and the stores again, sync and the queue started (each
// queue replayed first), and the commands that waited go on. Without a Suspend it does nothing.
// A suspension or background refresh under way is ended, not waited out: every wait of it ends at
// its cancel (the files' close included), and it starts again what it had stopped as it ends
// (endTransit). Resume answers once that is done, and says what became of it, never nil for an
// engine that stayed suspended; it waits no longer than ctx.
func (e *Engine) Resume(ctx context.Context) error {
	e.mu.Lock()
	if tr := e.transit; tr != nil {
		tr.wanted = context.WithoutCancel(ctx)
		tr.cancel()
		e.log.Info("resume", "under_way", true)
		e.mu.Unlock()
		select {
		case <-tr.done:
			e.mu.Lock()
			defer e.mu.Unlock()
			return tr.err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	defer e.mu.Unlock()
	if !e.suspended {
		return nil
	}
	begun := time.Now()
	err := e.resume(ctx)
	if err != nil {
		// The error's text is left out: it may carry what a server said.
		e.log.Warn("resume", "ms", time.Since(begun).Milliseconds(), "failed", true)
		return err
	}
	e.log.Info("resume", "ms", time.Since(begun).Milliseconds())
	return nil
}

// resume is Resume's work on a suspended engine; held by e.mu.
func (e *Engine) resume(ctx context.Context) error {
	if err := e.openFiles(ctx); err != nil {
		return err
	}
	return e.restart(ctx)
}

// restart starts again what a suspension stopped, on files that are open: the reminders, the work
// behind the answers, the commands, sync and the queue, and the store's upkeep. Each part that was
// not stopped is left as it runs. Held by e.mu.
func (e *Engine) restart(ctx context.Context) error {
	e.beside.ResumeReminders()
	e.behind.Open()
	// What a look the suspension cut short (or held back) was for is looked at again.
	e.attention.Resume()
	// What push's switches a suspension cut short are carried out again.
	if e.pushes != nil {
		e.pushes.Resume(ctx)
	}
	// The commands go on at once; the queues' replay runs beside them, never ahead.
	e.suspended = false
	e.server.Release()
	// Sync begins behind the answer, once the paused run has drained (#307).
	err := e.coordinator.Resume(ctx)
	e.startUpkeep()
	return err
}

// RefreshOnce is a background pass while suspended (iOS waking the app to refresh): the files
// opened, each account's queue sent and the account brought in step until deadline
// (mail.Coordinator.RefreshOnce), then the files closed again. While not suspended it is
// mail.ErrRunning.
func (e *Engine) RefreshOnce(ctx context.Context, deadline time.Time) (mail.Refresh, error) {
	tr, err := e.beginTransit(ctx, true)
	if err != nil {
		return mail.Refresh{}, err
	}
	if tr == nil {
		return mail.Refresh{}, mail.ErrRunning
	}
	begun := e.logRefreshBegun(deadline, "")
	if err := e.openFiles(ctx); err != nil {
		e.endTransit(tr, true)
		e.logRefreshEnded(begun, "", err)
		return mail.Refresh{}, err
	}
	e.beside.ResumeReminders()
	run, unrun := stoppedBy(ctx, tr.stop)
	defer unrun()
	r, err := e.coordinator.RefreshOnce(run, deadline)
	err = errors.Join(err, e.endRefresh(run, tr, deadline))
	e.logRefreshEnded(begun, "", err)
	return r, err
}

// RefreshAccount brings one account in step until deadline (mail.Coordinator.RefreshAccount): on
// a one-shot engine (OpenOnce) as it stands, on a suspended one with the files opened around it as
// RefreshOnce does. On a running engine it is mail.ErrRunning.
func (e *Engine) RefreshAccount(ctx context.Context, account model.AccountID, deadline time.Time) (mail.AccountRefresh, error) {
	e.mu.Lock()
	if e.suspended || e.transit != nil {
		e.mu.Unlock()
		return e.refreshSuspended(ctx, account, deadline)
	}
	// A one-shot engine (or a running one, which the coordinator refuses): no return ends this, so
	// e.mu stays held through it.
	defer e.mu.Unlock()
	// Begun before the refresh, so a kill during it leaves a begin with no end in the log.
	begun := e.logRefreshBegun(deadline, account)
	r, err := e.coordinator.RefreshAccount(ctx, account, deadline)
	if errors.Is(err, mail.ErrRunning) {
		e.logRefreshEnded(begun, account, err)
		return r, err
	}
	// What the refresh moved is handed over before the caller goes on (a one-shot engine
	// closes), until the deadline.
	e.settleUntil(ctx, deadline)
	e.logRefreshEnded(begun, account, err)
	return r, err
}

// refreshSuspended is RefreshAccount on a suspended engine: the files opened around the refresh,
// which a return ends.
func (e *Engine) refreshSuspended(ctx context.Context, account model.AccountID, deadline time.Time) (mail.AccountRefresh, error) {
	tr, err := e.beginTransit(ctx, true)
	if err != nil {
		return mail.AccountRefresh{}, err
	}
	if tr == nil {
		return e.RefreshAccount(ctx, account, deadline)
	}
	begun := e.logRefreshBegun(deadline, account)
	if err := e.openFiles(ctx); err != nil {
		e.endTransit(tr, true)
		e.logRefreshEnded(begun, account, err)
		return mail.AccountRefresh{}, err
	}
	e.beside.ResumeReminders()
	run, unrun := stoppedBy(ctx, tr.stop)
	defer unrun()
	r, err := e.coordinator.RefreshAccount(run, account, deadline)
	err = errors.Join(err, e.endRefresh(run, tr, deadline))
	e.logRefreshEnded(begun, account, err)
	return r, err
}

// logRefreshBegun logs a background refresh as it begins, with the time to its deadline, and
// answers when: an app iOS kills during it writes nothing after. An account's refresh names it.
func (e *Engine) logRefreshBegun(deadline time.Time, account model.AccountID) time.Time {
	begun := time.Now()
	fields := []any{"stage", "begin", "given_ms", deadline.Sub(begun).Milliseconds()}
	if account != "" {
		fields = append(fields, "account", string(account))
	}
	e.log.Info("refresh", fields...)
	return begun
}

// logRefreshEnded logs a background refresh begun at begun as it ends, and whether it failed.
func (e *Engine) logRefreshEnded(begun time.Time, account model.AccountID, err error) {
	fields := []any{"ms", time.Since(begun).Milliseconds()}
	if account != "" {
		fields = append(fields, "account", string(account))
	}
	if err != nil {
		// The error's text is left out: it may carry what a server said.
		e.log.Warn("refresh", append(fields, "failed", true)...)
		return
	}
	e.log.Info("refresh", fields...)
}

// settleUntil lets the reminders asked for be handed over, until ctx ends or deadline passes.
func (e *Engine) settleUntil(ctx context.Context, deadline time.Time) {
	bounded, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	_ = e.beside.SettleReminders(bounded)
}

// remindersPlanned lets the reminders a background pass asked for be planned, until ctx ends or
// deadline passes, then pauses them again before the files close (what is left is planned at the
// resume); ErrStillBusy when one outlived its cancel.
func (e *Engine) remindersPlanned(ctx context.Context, deadline time.Time) error {
	e.settleUntil(ctx, deadline)
	if err := e.beside.PauseReminders(ctx); err != nil && !e.within(e.beside.SettleReminders) {
		return ErrStillBusy
	}
	return nil
}

// closeFiles closes the stores' files and lets the home's lock go, waiting for a connection still
// in use until ctx's deadline (the stores' own wait without one).
func (e *Engine) closeFiles(ctx context.Context) error {
	// The work summed since the last write goes to the store before it closes (a suspended app may
	// never run again).
	if e.journal != nil {
		_ = e.journal.FlushWork(ctx)
	}
	var err error
	if e.stores.Suspend != nil {
		err = e.stores.Suspend(ctx)
	}
	err = errors.Join(err, e.db.Suspend(ctx))
	e.lock.Release()
	return err
}

// openFiles takes the home's lock again and opens the stores' files; failing part-way it closes
// what it opened, so nothing is held.
func (e *Engine) openFiles(ctx context.Context) error {
	if err := e.lock.Retake(); err != nil {
		return err
	}
	err := e.db.Resume()
	if err == nil && e.stores.Resume != nil {
		err = e.stores.Resume()
	}
	if err != nil {
		grace, cancel := e.closeGrace(context.WithoutCancel(ctx))
		defer cancel()
		return errors.Join(err, e.closeFiles(grace))
	}
	return nil
}
