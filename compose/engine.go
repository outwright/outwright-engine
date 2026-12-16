// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package compose

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/outwright/outwright-engine/adapters/mime"
	"github.com/outwright/outwright-engine/adapters/relay"
	"github.com/outwright/outwright-engine/adapters/retry"
	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/commands/settings"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/platform"
	"github.com/outwright/outwright-engine/platform/fake"
	"github.com/outwright/outwright-engine/protocol"
	"github.com/outwright/outwright-engine/services/accounts"
	"github.com/outwright/outwright-engine/services/activity"
	"github.com/outwright/outwright-engine/services/davsync"
	"github.com/outwright/outwright-engine/services/diagnostics"
	"github.com/outwright/outwright-engine/services/mail"
	"github.com/outwright/outwright-engine/services/notices"
	"github.com/outwright/outwright-engine/services/push"
	"github.com/outwright/outwright-engine/services/setup"
	"github.com/outwright/outwright-engine/store"
	"github.com/outwright/outwright-engine/transport"
)

// Engine is the engine of one home, composed as Options says and started: its store, log, lock,
// services and protocol server. The daemon serves it on its socket (Listen); an app links it and
// talks to it in process (Pipe), and suspends and resumes it as its system does.
type Engine struct {
	log *slog.Logger
	// closeGrace bounds each wait of Close (Options.CloseGrace).
	closeGrace func(context.Context) (context.Context, context.CancelFunc)
	logFile    *logFile
	// unnote takes the log away from the protocol clients' asks to wait (retry.Shared).
	unnote      func()
	lock        *transport.HomeLock
	db          *store.Store
	stores      Stores
	coordinator *mail.Coordinator
	// beside plans the reminders on a goroutine of its own, paused with the store.
	beside *davsync.Service
	// behind runs the work the engine's parts start behind an answer, halted at Suspend and Close
	// before the store closes; attention's looks run on it.
	behind    *model.Behind
	attention *accounts.Attention
	// journal sums the work; what it has not written is written before the store's files close
	// (closeFiles, Close).
	journal *diagnostics.Journal
	// pushes is closed at Close, before the store, so no renewal writes to a closed store.
	pushes *push.Service
	server *transport.Server
	// stopAnnouncing ends the new-mail announcer and waits for it, nil when there is none.
	stopAnnouncing func()
	// upkeepMu guards stopUpkeep, which stops the store's upkeep and waits for it; nil while none runs.
	upkeepMu   sync.Mutex
	stopUpkeep func()
	// home is the engine's home: the store's disk is the one it is on.
	home string

	mu        sync.Mutex
	suspended bool
	closeOnce sync.Once
}

// quieting is a notifier whose reminders come quietly while quiet says so at their firing (the
// Mac's: the bell's Do Not Disturb is the engine's there).
type quieting interface {
	QuietWhen(quiet func(at time.Time) bool)
}

// allowing is an announcer that can say whether the owner allows its notices (the Mac's).
type allowing interface {
	Allowed() bool
}

// oneShotCacheKiB is each store connection's page cache in the one-shot mode.
const oneShotCacheKiB = 256

// cancelGrace is how long Suspend gives the jobs it cancelled to end.
const cancelGrace = 2 * time.Second

// ErrRunning is another engine holding the home: transport.ErrRunning, for whoever composes an
// engine without speaking to the transport (the phone's binding).
var ErrRunning = transport.ErrRunning

// Start opens home's engine, composed as o says, and starts it: the queues are replayed (for
// mail.ReplayDeadline at most), then each account is watched and polled until ctx ends or Close.
// Another engine of the same home is transport.ErrRunning.
func Start(ctx context.Context, o Options, home string) (*Engine, error) {
	return start(ctx, o, home, true)
}

// OpenOnce opens home's engine, composed as o says, in the one-shot mode: commands are served (Pipe,
// OwnerPipe) but nothing is synced or replayed until RefreshAccount, as the phone's notification
// extension and background work need. Close lets every lock go. Another engine of the same home
// is transport.ErrRunning.
func OpenOnce(ctx context.Context, o Options, home string) (*Engine, error) {
	return start(ctx, o, home, false)
}

func start(ctx context.Context, o Options, home string, syncing bool) (*Engine, error) {
	if err := os.MkdirAll(home, 0o700); err != nil {
		return nil, err
	}
	logFile, err := openLog(filepath.Join(home, "daemon.log"), logLimit, logKeep)
	if err != nil {
		return nil, err
	}
	e := &Engine{logFile: logFile, log: slog.New(slog.NewJSONHandler(logFile, nil))}
	// A server asking to wait, as the protocol clients wait it out: its command, code and wait (the
	// log names no server).
	e.unnote = retry.Shared.SetNoted(func(n retry.Note) {
		e.log.Info("server asked to wait", "protocol", n.Protocol, "command", n.Command, "code", n.Code, "ms", n.Pause.Milliseconds())
	})
	if err := e.open(ctx, o, home, syncing); err != nil {
		e.Close()
		return nil, err
	}
	// The engine's opening is in the log: a one-shot one (the phone woken in the background) shows
	// as such, so a kill after it shows an opening with no closing.
	e.log.Info("open", "syncing", syncing)
	return e, nil
}

func (e *Engine) open(ctx context.Context, o Options, home string, syncing bool) error {
	e.closeGrace = o.CloseGrace
	if e.closeGrace == nil {
		e.closeGrace = func(ctx context.Context) (context.Context, context.CancelFunc) {
			return context.WithTimeout(ctx, cancelGrace)
		}
	}
	log := e.log
	// The lock first: only the one engine of this home opens its store.
	lock, err := transport.LockHome(home)
	if errors.Is(err, transport.ErrRunning) {
		return err
	}
	if err != nil {
		log.Error("lock", "err", err.Error())
		return err
	}
	e.lock, e.home = lock, home
	storePath := filepath.Join(home, "outwright.db")
	open := func(path string) (*store.Store, error) { return store.OpenWith(path, o.storeOptions()) }
	if !syncing {
		// The one-shot mode is the notification extension's, within iOS's 24 MB for it.
		open = func(path string) (*store.Store, error) { return store.OpenSmall(path, oneShotCacheKiB) }
	}
	_, statErr := os.Stat(storePath)
	fresh := errors.Is(statErr, os.ErrNotExist)
	db, err := open(storePath)
	if err != nil {
		log.Error("store", "err", err.Error())
		return err
	}
	e.db = db
	secrets := o.Platform.Secrets
	if secrets == nil {
		// A system whose secret store is not here yet: passwords live as long as the process.
		log.Warn("secrets", "store", "memory")
		secrets = &fake.Secrets{}
	}
	var shared platform.Secrets
	if h, ok := secrets.(platform.HomeSecrets); ok {
		// Each home its own secrets: another home's engine never reads the owner's.
		if identity := homeIdentity(home); identity != "" {
			shared, secrets = secrets, h.ForHome(identity)
		}
	}
	if o.Sealer != nil {
		// Before anything writes: decrypted mail is never stored decrypted.
		db.SetSealer(o.Sealer(secrets))
	}
	var protections []mail.Protection
	if o.Protections != nil {
		list, stores, err := o.Protections(storePath, secrets)
		if err != nil {
			log.Error("protections", "err", err.Error())
			return err
		}
		e.stores, protections = stores, list
	}
	if shared != nil {
		// Before anything reads them: a home kept before it had a secret service of its own
		// brings its secrets there, once.
		moveHomeSecrets(ctx, db, shared, secrets, e.stores, fresh, log)
	}
	accts := newAccounts(o, db, secrets)
	accts.Log = log
	e.behind = &model.Behind{}
	accts.Behind = e.behind
	// An account kept before accounts had a mail type gets its provider's once, before any sync
	// goes by it.
	if err := accts.DecideMailVia(ctx); err != nil {
		log.Error("mail type", "err", err.Error())
	}
	if accts.Browser == nil {
		// A system whose browser is not here yet: no provider signs in.
		log.Warn("browser", "system", "none")
	}
	events := &mailEvents{}
	// Each sync and send is noted in the diagnostics journal, by its code, and each piece of work
	// summed in it; what needs the owner's attention is read from it (its newest mail sync and
	// send), beside the composition's sources, and looked at again on each note, the clients told
	// when it changed.
	var attention *accounts.Attention
	journal := diagnostics.New(diagnostics.Config{Store: db, Noted: func(id model.AccountID) { attention.Look(id) }})
	e.journal = journal
	board := workBoard(o.Now, events, log, journal)
	attention = accounts.NewAttention(accts.Providers, events.Attention)
	attention.Behind = e.behind
	e.attention = attention
	accts.Providers.RegisterAttention(journal)
	events.attention = attention
	notify := o.Platform.Notify
	if notify == nil {
		// A system whose notifications are not here yet: reminders are kept, never shown.
		log.Warn("notifications", "system", "none")
		notify = &fake.Notifier{}
	}
	if q, ok := notify.(quieting); ok {
		// Reminders come quietly under the bell's Do Not Disturb, as the phone's do.
		q.QuietWhen(func(at time.Time) bool {
			until, err := db.DoNotDisturb(context.Background())
			return err == nil && at.Before(until)
		})
	}
	// One turn per account, for its mail, calendars and contacts alike.
	locks := &accounts.Locks{}
	calendars := &davEvents{}
	bases := graphBases(accts.Providers)
	beside := davsync.New(davsync.Config{
		Store: db, Accounts: accts, Locks: locks, Notifier: notify, Events: calendars, Journal: journal, Zone: systemZone, Log: log,
		GraphBases: bases, Now: o.Now, Board: board,
	})
	coordinator := mail.NewCoordinator(mail.CoordinatorConfig{
		Budget: o.Connections,
		Store:  db, Accounts: accts, Locks: locks, Events: events, Journal: journal, SyncJournal: journal, Log: log,
		Companion: beside, Protections: mail.NewProtections(protections...),
		GraphBase: func(a model.Account) string { return bases[a.Provider] }, Board: board,
	})
	e.coordinator = coordinator
	e.beside = beside
	pieces := Pieces{Store: db, Accounts: accts, Mail: coordinator, Attention: attention, Behind: e.behind}
	if o.AddressSources != nil {
		accts.Sources = o.AddressSources(pieces)
	}
	if o.Attention != nil {
		for _, src := range o.Attention(pieces) {
			accts.Providers.RegisterAttention(src)
		}
	}
	pushes := newPush(o, pieces, secrets, journal, log)
	e.pushes = pushes
	if pushes != nil && !syncing {
		// Mail a background refresh brought that came without a push has push check itself. Not on
		// an engine whose sync runs: the notification extension cannot claim the pushes' mail
		// beside it, so that mail is no sign of a missed push.
		events.mailAdded = pushes.MailAdded
	}
	var extra func(*commands.Registry)
	if o.Extra != nil {
		extra = func(r *commands.Registry) { o.Extra(r, pieces) }
	}
	var allowed func() bool
	if a, ok := o.Platform.Announce.(allowing); ok {
		allowed = a.Allowed
	}
	var ownSettings func(*settings.Registry)
	if o.Settings != nil {
		ownSettings = func(r *settings.Registry) { o.Settings(r, pieces) }
	}
	var parts []setup.Part
	if o.SetupParts != nil {
		parts = o.SetupParts(pieces)
	}
	set := OpenSettings(accts, coordinator, beside, ownSettings)
	server, err := transport.New(transport.Config{
		Home: home, Version: o.version(), Plan: o.Plan,
		Registry: registry(home, o.Plan, o.version(), accts, coordinator, beside, extra, o.Platform.LocaleService(),
			Setups(accts, coordinator, o.Platform.Neighbours, o.Platform.DeviceName(), parts...), pushes, allowed, set, attention, journal, runningWork(board)),
		Settings: set, Grants: set.Grants(),
		Platform: o.Platform, Rules: db, Lock: lock, Log: log, Active: db.NoteOwner,
	})
	if err != nil {
		log.Error("serve", "err", err.Error())
		return err
	}
	e.server = server
	events.to = server
	calendars.to = server
	if !syncing {
		return coordinator.StartPaused(ctx)
	}
	if o.Platform.Announce != nil {
		// The engine announces new mail itself (the Mac's daemon): each change bringing mail may.
		announcer := notices.New(notices.Config{Store: db, Show: o.Platform.Announce, Locale: o.Platform.LocaleService(),
			Now: o.Now, Log: log})
		announcing, stop := context.WithCancel(ctx)
		done := make(chan struct{})
		e.stopAnnouncing = func() {
			stop()
			<-done
		}
		events.added = announcer.Kick
		go func() {
			defer close(done)
			announcer.Run(announcing)
		}()
	}
	// Sync begins behind the answer: the queues are replayed, then the accounts watched.
	if err := coordinator.Start(ctx); err != nil {
		log.Error("sync", "err", err.Error())
	}
	e.startUpkeep()
	return nil
}

// startUpkeep runs the store's upkeep in the background (store.RunUpkeep) until it is done, and
// again whenever the store wants it (store.UpkeepWanted), until haltUpkeep stops it. Only a running
// engine has it: never the one-shot mode.
func (e *Engine) startUpkeep() {
	e.upkeepMu.Lock()
	defer e.upkeepMu.Unlock()
	if e.stopUpkeep != nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	e.stopUpkeep = func() {
		cancel()
		<-done
	}
	go func() {
		defer close(done)
		keepUpkeep(ctx, e.log, e.db.UpkeepWanted(), upkeepBackoff{first: upkeepRetryFirst, most: upkeepRetryMost},
			func(ctx context.Context) error {
				return e.db.RunUpkeep(ctx, store.UpkeepOptions{FreeSpace: func() (int64, error) { return freeSpace(e.home) },
					DecodeName:    func(name string) string { return mime.FileName(map[string]string{"filename": name}, nil) },
					NamesFromBody: namesFromBody})
			})
	}()
}

// upkeepRetryFirst and upkeepRetryMost bound the waits before an upkeep that failed is tried again.
const (
	upkeepRetryFirst = 5 * time.Second
	upkeepRetryMost  = 10 * time.Minute
)

// upkeepBackoff is how long keepUpkeep waits after a failure: first, doubling up to most. after
// starts a wait and answers its end; nil is a timer. A test sets it to end the wait by hand.
type upkeepBackoff struct {
	first, most time.Duration
	after       func(time.Duration) <-chan time.Time
}

// keepUpkeep runs run until ctx ends: at once, again whenever wanted says the store wants it, and
// after a failure (logged) again after a wait that doubles from the backoff's first to its most,
// until one succeeds.
func keepUpkeep(ctx context.Context, log *slog.Logger, wanted <-chan struct{}, b upkeepBackoff, run func(context.Context) error) {
	wait := time.Duration(0)
	for {
		var retry <-chan time.Time
		var t *time.Timer
		if err := run(ctx); err != nil && ctx.Err() == nil {
			wait = min(max(wait*2, b.first), b.most)
			log.Warn("upkeep", "cause", store.Cause(err), "retry_s", int(wait.Seconds()))
			if b.after != nil {
				retry = b.after(wait)
			} else {
				t = time.NewTimer(wait)
				retry = t.C
			}
		} else {
			wait = 0
		}
		select {
		case <-ctx.Done():
		case <-wanted:
		case <-retry:
		}
		if t != nil {
			t.Stop()
		}
		if ctx.Err() != nil {
			return
		}
	}
}

// haltUpkeep stops the store's upkeep and waits for it: the group under way ends (maxHold at most)
// and no other starts.
func (e *Engine) haltUpkeep() {
	e.upkeepMu.Lock()
	defer e.upkeepMu.Unlock()
	if e.stopUpkeep != nil {
		e.stopUpkeep()
		e.stopUpkeep = nil
	}
}

// newPush is the phone's push on the engine's pieces: only with a relay and the platform's
// attestation, else nil (push not offered). Each push's note goes in journal.
func newPush(o Options, p Pieces, secrets platform.Secrets, journal push.Journal, log *slog.Logger) *push.Service {
	if o.Relay == nil || o.Platform.Attest == nil {
		return nil
	}
	var methods []push.Method
	if o.PushMethods != nil {
		methods = o.PushMethods(p)
	}
	return push.New(push.Config{
		Relay:  &relay.Client{Base: o.Relay, HTTP: &http.Client{Timeout: 30 * time.Second}},
		Attest: o.Platform.Attest, Store: p.Store, Secrets: secrets, Environment: o.APNs, Methods: methods, Log: log,
		// The coordinator's own refresh, not the engine's: a command runs on an engine that is
		// not suspended, and the engine's would wait on a Suspend that waits on the command.
		Refresh: p.Mail, Journal: journal,
	})
}

// Listen serves the engine on its home's socket until ctx ends.
func (e *Engine) Listen(ctx context.Context) error {
	err := e.server.Listen(ctx)
	if err != nil && !errors.Is(err, transport.ErrRunning) {
		e.log.Error("serve", "err", err.Error())
	}
	return err
}

// Pipe serves one in-process connection, as a client on the same process speaks to the engine,
// and answers the client's end.
func (e *Engine) Pipe(ctx context.Context) net.Conn { return e.server.Pipe(ctx) }

// OwnerPipe serves the owner's own in-process connection, the app that links the engine: nothing
// on it is gated (transport.Server.OwnerPipe).
func (e *Engine) OwnerPipe(ctx context.Context) net.Conn { return e.server.OwnerPipe(ctx) }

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
// harmless.
func (e *Engine) Suspend(ctx context.Context) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.suspended {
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
	work, final, done := suspendTimes(ctx, begun)
	defer done()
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
	// The reminders after sync, which may ask for them as it stops: what was asked is handed over
	// within the work's time, then the plans pause.
	_ = e.beside.SettleReminders(work)
	if err := e.beside.PauseReminders(work); err != nil && e.beside.SettleReminders(final) != nil {
		busy = append(busy, "reminders")
	}
	remindersMs := stages.lap()
	// The work behind the answers last: sync's notes (a look at what needs attention) start it.
	if !e.haltBehindBy(work, final) {
		busy = append(busy, "behind")
	}
	behindMs := stages.lap()
	e.suspended = true
	closed := e.closeFiles(final)
	if closed != nil {
		busy = append(busy, "stores")
	}
	storesMs := stages.lap()
	fields := []any{"ms", time.Since(begun).Milliseconds(), "commands_ms", commandsMs, "sync_ms", syncMs,
		"reminders_ms", remindersMs, "behind_ms", behindMs, "stores_ms", storesMs}
	if syncRunning != nil {
		fields = append(fields, "sync_running", syncRunning)
	}
	if len(busy) == 0 {
		e.log.Info("suspend", fields...)
		return nil
	}
	e.log.Warn("suspend", append(fields, "busy", strings.Join(busy, ","))...)
	return errors.Join(ErrStillBusy, closed)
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
func suspendTimes(ctx context.Context, begun time.Time) (work, final context.Context, done func()) {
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
	final, cancelFinal := context.WithDeadline(context.WithoutCancel(ctx), later(deadline, begun.Add(closeFloor)))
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
func (e *Engine) Resume(ctx context.Context) error {
	e.mu.Lock()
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
	if err := e.openFiles(); err != nil {
		return err
	}
	e.beside.ResumeReminders()
	e.behind.Open()
	// What a look the suspension cut short (or held back) was for is looked at again.
	e.attention.Resume()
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
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.suspended {
		return mail.Refresh{}, mail.ErrRunning
	}
	begun := e.logRefreshBegun(deadline, "")
	if err := e.openFiles(); err != nil {
		e.logRefreshEnded(begun, "", err)
		return mail.Refresh{}, err
	}
	e.beside.ResumeReminders()
	r, err := e.coordinator.RefreshOnce(ctx, deadline)
	err = errors.Join(err, e.remindersPlanned(ctx, deadline), e.closeFiles(context.Background()))
	e.logRefreshEnded(begun, "", err)
	return r, err
}

// RefreshAccount brings one account in step until deadline (mail.Coordinator.RefreshAccount): on
// a one-shot engine (OpenOnce) as it stands, on a suspended one with the files opened around it as
// RefreshOnce does. On a running engine it is mail.ErrRunning.
func (e *Engine) RefreshAccount(ctx context.Context, account model.AccountID, deadline time.Time) (mail.AccountRefresh, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.suspended {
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
	begun := e.logRefreshBegun(deadline, account)
	if err := e.openFiles(); err != nil {
		e.logRefreshEnded(begun, account, err)
		return mail.AccountRefresh{}, err
	}
	e.beside.ResumeReminders()
	r, err := e.coordinator.RefreshAccount(ctx, account, deadline)
	err = errors.Join(err, e.remindersPlanned(ctx, deadline), e.closeFiles(context.Background()))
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
func (e *Engine) openFiles() error {
	if err := e.lock.Retake(); err != nil {
		return err
	}
	err := e.db.Resume()
	if err == nil && e.stores.Resume != nil {
		err = e.stores.Resume()
	}
	if err != nil {
		return errors.Join(err, e.closeFiles(context.Background()))
	}
	return nil
}

// Close stops the engine and closes what it opened; a second call does nothing.
func (e *Engine) Close() {
	e.closeOnce.Do(func() {
		begun := time.Now()
		if e.unnote != nil {
			e.unnote()
		}
		if e.stopAnnouncing != nil {
			e.stopAnnouncing()
		}
		e.haltUpkeep()
		if e.coordinator != nil {
			e.coordinator.Stop()
		}
		if e.beside != nil {
			// The reminder being handed over gets cancelGrace: the home's lock must go even while
			// the system holds it (#301).
			grace, cancel := e.closeGrace(context.Background())
			_ = e.beside.PauseReminders(grace)
			cancel()
		}
		if e.pushes != nil {
			e.pushes.Close()
		}
		if e.behind != nil {
			grace, cancel := context.WithTimeout(context.Background(), cancelGrace)
			_ = e.haltBehind(grace)
			cancel()
		}
		if e.journal != nil {
			grace, cancel := e.closeGrace(context.Background())
			_ = e.journal.FlushWork(grace)
			cancel()
		}
		e.stores.close()
		if e.db != nil {
			_ = e.db.Close()
		}
		// The close is logged with its time, so a report shows where an engine's end went (#301);
		// before the lock goes, so no engine opened after it writes the log meanwhile.
		e.log.Info("close", "ms", time.Since(begun).Milliseconds())
		if e.lock != nil {
			e.lock.Release()
		}
		_ = e.logFile.Close()
	})
}

// homeIdentity is what tells the home's secrets apart from every other home's: "" for the owner's
// own home (protocol.OwnersHome), else the first 16 hex digits of the SHA-256 of its canonical path.
func homeIdentity(home string) string {
	canonical := canonicalPath(home)
	if owners, err := protocol.OwnersHome(); err == nil && canonicalPath(owners) == canonical {
		return ""
	}
	sum := sha256.Sum256([]byte(canonical))
	return hex.EncodeToString(sum[:8])
}

// canonicalPath is the path absolute, its links followed where it is there, and cleaned.
func canonicalPath(path string) string {
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	if real, err := filepath.EvalSymlinks(path); err == nil {
		path = real
	}
	return filepath.Clean(path)
}

// namesFromBody is the names a message's body gives the parts its sender named, by IMAP section
// (the upkeep's naming of files kept without one); none when it cannot be read.
func namesFromBody(raw []byte) map[string]string {
	m, err := mime.Parse(raw, mime.DefaultLimits())
	if err != nil {
		return nil
	}
	names := map[string]string{}
	for _, a := range m.Attachments {
		if a.Named && a.Section != "" {
			names[a.Section] = a.Filename
		}
	}
	return names
}
