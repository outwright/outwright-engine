// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package compose

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/outwright/outwright-engine/adapters/httpx"
	"github.com/outwright/outwright-engine/adapters/mime"
	"github.com/outwright/outwright-engine/adapters/relay"
	"github.com/outwright/outwright-engine/adapters/retry"
	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/commands/settings"
	"github.com/outwright/outwright-engine/commands/transfer"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/platform"
	"github.com/outwright/outwright-engine/platform/fake"
	"github.com/outwright/outwright-engine/protocol"
	"github.com/outwright/outwright-engine/services/accounts"
	"github.com/outwright/outwright-engine/services/calendar"
	"github.com/outwright/outwright-engine/services/davsync"
	"github.com/outwright/outwright-engine/services/diagnostics"
	"github.com/outwright/outwright-engine/services/fault"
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
	// closeFloor is the least a suspension keeps past a deadline already reached (Options.CloseFloor).
	closeFloor time.Duration
	// pipeGrace bounds the last answers of an engine that closes itself (Options.PipeGrace).
	pipeGrace func(context.Context) (context.Context, context.CancelFunc)
	logFile   *logFile
	// unnote takes the log away from the protocol clients' asks to wait (retry.Shared).
	unnote func()
	lock   *transport.HomeLock
	// selfClose is closeSoon's once; listening is Listen called, whose caller then closes; quitting
	// ends the pipes of a linked engine that closes itself (quit).
	selfClose   sync.Once
	listening   atomic.Bool
	quitting    context.Context
	quit        context.CancelFunc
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

	// mu guards suspended and transit, and is held only to read or change them (and while files
	// open again at a return): no wait of a suspension or a background refresh is made under it.
	mu        sync.Mutex
	suspended bool
	// transit is the suspension or background refresh under way, nil when none: a return ends it.
	transit   *transit
	closeOnce sync.Once
	// closing is called as a suspension begins to close the files, nil but in a test that holds it
	// there.
	closing func()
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

// pipeGrace is how long a linked engine closing itself leaves its pipes open for the last
// answers: as long as a stopping daemon gives its clients.
const pipeGrace = 500 * time.Millisecond

// readTime is how long a read of the store, made where no caller's context reaches, may take.
const readTime = 10 * time.Second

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
	// The lock first: only the one engine of this home opens anything in it. A home another
	// engine holds is left alone, its log too.
	lock, lockErr := transport.LockHome(home)
	if errors.Is(lockErr, transport.ErrRunning) {
		return nil, lockErr
	}
	// Before the log, the store or anything else of the home is opened.
	var erased error
	if lockErr == nil {
		erased = o.beforeOpen(home)
	}
	limit := o.LogLimit
	if limit <= 0 {
		limit = logLimit
	}
	logFile, err := openLog(filepath.Join(home, "daemon.log"), limit, logKeep)
	if err != nil {
		if lock != nil {
			lock.Release()
		}
		return nil, cmp.Or(lockErr, err)
	}
	e := &Engine{lock: lock, home: home, logFile: logFile, log: slog.New(slog.NewJSONHandler(logFile, nil))}
	e.quitting, e.quit = context.WithCancel(context.WithoutCancel(ctx))
	if lockErr != nil {
		e.log.Error("lock", "err", lockErr.Error())
		e.Close()
		return nil, lockErr
	}
	if erased != nil {
		e.log.Error("before open", "err", erased.Error())
		e.Close()
		return nil, erased
	}
	// The home is kept out of the device's backups, each time in case the folder was made anew:
	// what it holds is synced again from the servers, so a backup of it only exposes the mailbox.
	// A device that can't keep it out still opens the mailbox.
	if b := o.Platform.Backups; b != nil {
		if err := b.Exclude(home); err != nil {
			e.log.Warn("home kept in backups", "error", err.Error())
		}
	}
	observeWire(e)
	// A server asking to wait, as the protocol clients wait it out: the account it was asked for,
	// its command, code and wait, and a client giving up on the command after its tries (the log
	// names no server).
	e.unnote = retry.Shared.SetNoted(func(n retry.Note) {
		attrs := []any{"protocol", n.Protocol, "command", n.Command, "code", n.Code}
		if n.Account != "" {
			attrs = append([]any{"account", n.Account}, attrs...)
		}
		if n.GaveUp {
			e.log.Info("server still asks to wait, gave up", append(attrs, "tries", retry.Tries)...)
			return
		}
		e.log.Info("server asked to wait", append(attrs, "ms", n.Pause.Milliseconds())...)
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
	e.pipeGrace = o.PipeGrace
	if e.pipeGrace == nil {
		e.pipeGrace = func(ctx context.Context) (context.Context, context.CancelFunc) {
			return context.WithTimeout(ctx, pipeGrace)
		}
	}
	e.closeGrace = o.CloseGrace
	e.closeFloor = closeFloor
	if o.CloseFloor != nil {
		e.closeFloor = *o.CloseFloor
	}
	if e.closeGrace == nil {
		e.closeGrace = func(ctx context.Context) (context.Context, context.CancelFunc) {
			return context.WithTimeout(ctx, cancelGrace)
		}
	}
	log := e.log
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
	if l, ok := secrets.(platform.LogTaker); ok {
		// A store that logs what it does itself (a sealing store moving values) logs here.
		l.SetLog(log)
	}
	secrets, shared := homeSecrets(secrets, home)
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
	accts := newAccounts(o, db, secrets, log)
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
	faults := fault.New(fault.Config{Told: events.Fault, Log: log, Now: o.Now})
	accts.Fault = faults
	// Each sync and send is noted in the diagnostics journal, by its code, and each piece of work
	// summed in it; what needs the owner's attention is read from it (its newest mail sync and
	// send), beside the composition's sources, and looked at again on each note, the clients told
	// when it changed.
	var attention *accounts.Attention
	journal := diagnostics.New(diagnostics.Config{Store: db, Log: log, Fault: faults, Noted: func(id model.AccountID) { attention.Look(id) }})
	e.journal = journal
	board := workBoard(o.Now, events, log, journal)
	attention = accounts.NewAttention(accts.Providers, events.Attention)
	attention.Behind = e.behind
	e.attention = attention
	accts.Providers.RegisterAttention(journal)
	// A new finding of the daily check, or a switch, is told to the clients at once: what the
	// account's settings offer (server_sign_in) changed, while no attention item did.
	accts.OAuthOfferChanged = events.Attention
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
			read, cancel := context.WithTimeout(context.Background(), readTime)
			defer cancel()
			until, err := db.DoNotDisturb(read)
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
		After: o.MailAfter, SievePort: o.SievePort, AutoRepliesChanged: func(id model.AccountID) { attention.Look(id) },
	})
	// The automatic replies' banner, looked at again whenever they change or a period ends.
	accts.Providers.RegisterAttention(coordinator.AutoReplies())
	e.coordinator = coordinator
	e.beside = beside
	pieces := Pieces{Store: db, Accounts: accts, Mail: coordinator, Attention: attention, Behind: e.behind, Fault: faults, Log: log,
		Home: home, Close: e.closeSoon, Transfers: transfer.New(), Version: o.version()}
	// The composition's folder names and hooks are made on the pieces, the coordinator among them,
	// so they join it here, before any account is synced.
	var reserved []string
	var after []func(context.Context, model.AccountID)
	if o.ReservedFolders != nil {
		reserved = o.ReservedFolders(pieces)
	}
	if o.AfterRefresh != nil {
		after = o.AfterRefresh(pieces)
	}
	coordinator.Extend(reserved, after)
	if o.AddressSources != nil {
		accts.Sources = o.AddressSources(pieces)
	}
	if o.Attention != nil {
		for _, src := range o.Attention(pieces) {
			accts.Providers.RegisterAttention(src)
		}
	}
	pushes := newPush(o, pieces, secrets, journal, log, events.Push)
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
	setups := o.setups(accts, coordinator, o.Platform.Neighbours, o.Platform.DeviceName(), parts...)
	if setups != nil {
		setups.Transfers = pieces.Transfers
	}
	server, err := transport.New(transport.Config{
		Home: home, Version: o.version(), Plan: o.Plan,
		Registry: registry(home, o.Plan, o.version(), accts, coordinator, beside, extra, o.Platform.LocaleService(),
			setups, pushes, allowed, set, attention, journal, runningWork(board)),
		Settings: set, Grants: set.Grants(),
		Platform: o.Platform, Rules: db, Lock: e.lock, Log: log, Active: db.NoteOwner,
		AppListening: faults.Connected,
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
				o := upkeepOptions()
				o.FreeSpace = func() (int64, error) { return freeSpace(e.home) }
				return e.db.RunUpkeep(ctx, o)
			})
	}()
}

// upkeepOptions are what every step of the upkeep needs to finish, but the disk's free space: a run
// without them leaves the steps they are for.
func upkeepOptions() store.UpkeepOptions {
	return store.UpkeepOptions{
		DecodeName:    func(name string) string { return mime.FileName(map[string]string{"filename": name}, nil) },
		NamesFromBody: namesFromBody, EventSeries: eventSeries}
}

// newPush is the phone's push on the engine's pieces: only with a relay and a way to prove the app to it,
// else nil (push not offered). Each push's note goes in journal; each account's push as
// it changes is told to told (the push broadcast).
func newPush(o Options, p Pieces, secrets platform.Secrets, journal push.Journal, log *slog.Logger, told func(push.StateChange)) *push.Service {
	if o.Relay == nil || o.RelayAuth == nil {
		return nil
	}
	var methods []push.Method
	if o.PushMethods != nil {
		methods = o.PushMethods(p)
	}
	client := relayHTTP(nil)
	client.Transport = o.RelayAuth(client.Transport)
	return push.New(push.Config{
		Relay: &relay.Client{Base: o.Relay, HTTP: client},
		Store: p.Store, Secrets: secrets, Environment: o.APNs, Methods: methods, Log: log,
		// The coordinator's own refresh, not the engine's: a command runs on an engine that is
		// not suspended, and the engine's would wait on a Suspend that waits on the command.
		Refresh: p.Mail, Journal: journal, Behind: p.Behind, Told: told, Fault: p.Fault,
	})
}

// relayHTTP is the client the push relay (and the closed push channels through it) is spoken to
// with: httpx's, so no proxy named in the environment sees the device's secret, its waits bounded,
// and the relay's 429 waited out by its Retry-After on waits (nil: retry.Shared).
func relayHTTP(waits *retry.Waits) *http.Client {
	return httpx.New(httpx.Config{Dial: 10 * time.Second, Header: 20 * time.Second, Total: 30 * time.Second,
		Protocol: "relay", Waits: waits})
}

// Listen serves the engine on its home's socket until ctx ends.
func (e *Engine) Listen(ctx context.Context) error {
	e.listening.Store(true)
	err := e.server.Listen(ctx)
	if err != nil && !errors.Is(err, transport.ErrRunning) {
		e.log.Error("serve", "err", err.Error())
	}
	return err
}

// Pipe serves one in-process connection, as a client on the same process speaks to the engine,
// and answers the client's end.
func (e *Engine) Pipe(ctx context.Context) net.Conn { return e.server.Pipe(e.untilClosing(ctx)) }

// OwnerPipe serves the owner's own in-process connection, the app that links the engine: nothing
// on it is gated (transport.Server.OwnerPipe).
func (e *Engine) OwnerPipe(ctx context.Context) net.Conn {
	return e.server.OwnerPipe(e.untilClosing(ctx))
}

// untilClosing is ctx, ended too when the engine closes itself (closeSoon).
func (e *Engine) untilClosing(ctx context.Context) context.Context {
	ctx, cancel := context.WithCancel(ctx)
	context.AfterFunc(e.quitting, cancel)
	return ctx
}

// Close stops the engine and closes what it opened; a second call does nothing.
func (e *Engine) Close() {
	e.closeOnce.Do(func() {
		unobserveWire(e)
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

// homeSecrets is the secrets of home, and shared the store they are a part of when the home has
// its own: nil for the owner's own home and for a store that keeps no homes apart. Each home has
// its own secrets, so another home's engine never reads the owner's.
func homeSecrets(secrets platform.Secrets, home string) (own, shared platform.Secrets) {
	if h, ok := secrets.(platform.HomeSecrets); ok {
		if identity := homeIdentity(home); identity != "" {
			return h.ForHome(identity), secrets
		}
	}
	return secrets, nil
}

// beforeOpen runs Options.BeforeOpen on home and its secrets.
func (o Options) beforeOpen(home string) error {
	if o.BeforeOpen == nil {
		return nil
	}
	secrets := o.Platform.Secrets
	if secrets == nil {
		secrets = &fake.Secrets{}
	}
	own, _ := homeSecrets(secrets, home)
	return o.BeforeOpen(home, own)
}

// closeSoon has the engine close once the commands under way have answered (Pieces.Close): a
// daemon's Listen returns, for it to exit, and a linked engine's pipes end, for its app to start
// it again. A question waiting on the owner is cancelled.
func (e *Engine) closeSoon() {
	e.selfClose.Do(func() {
		if e.server == nil {
			return
		}
		e.server.StopWhenDone()
		go func() {
			<-e.server.Stopped()
			if e.listening.Load() {
				// Listen's caller closes, once it returns.
				return
			}
			grace, cancel := e.pipeGrace(e.quitting)
			e.server.Drain(grace)
			cancel()
			e.quit()
			e.Close()
		}()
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

// eventSeries is a calendar object the store keeps read as its series: Graph's JSON for a Graph
// account, else iCalendar (the upkeep's join links' fill).
func eventSeries(object []byte, graph bool) (model.EventSeries, bool) {
	if graph {
		return calendar.GraphSeries(object, nil)
	}
	s, err := calendar.EventFrom(object)
	return s, err == nil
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
