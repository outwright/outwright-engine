// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/outwright/outwright-engine/adapters/dav"
	"github.com/outwright/outwright-engine/adapters/graph"
	"github.com/outwright/outwright-engine/adapters/imap"
	"github.com/outwright/outwright-engine/adapters/jmap"
	"github.com/outwright/outwright-engine/adapters/oauth"
	"github.com/outwright/outwright-engine/adapters/retry"
	"github.com/outwright/outwright-engine/adapters/smtp"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/accounts"
	"github.com/outwright/outwright-engine/services/activity"
	"github.com/outwright/outwright-engine/services/failure"
	"github.com/outwright/outwright-engine/store"
)

const (
	// PollInterval is how often every folder of every account is brought in step while the
	// Inboxes are watched: Swift's background refresh, the only folder sync it ran unasked.
	PollInterval = 15 * time.Minute
	// ActionDelay is how long after a change is queued its account's queue is sent (more changes
	// made meanwhile go with it).
	ActionDelay = time.Second
	// BackoffMin and BackoffMax bound the wait before a watch that failed tries again: twice as
	// long each time, from the one up to the other.
	BackoffMin = 2 * time.Second
	BackoffMax = time.Minute
	// ReplayDeadline is how long a run's start waits for the queues' replay, every account at once,
	// before the watch begins.
	ReplayDeadline = 10 * time.Second
	// SearchLimit is how long each account is given to answer a search on the servers, every
	// account at once. Each account's finds are told as it answers, so a slow one holds back no
	// other's; the limit only ends the wait for a server that stopped answering (#170).
	SearchLimit = 60 * time.Second
	// journalRepeat is how long a failure the same as the last one logged waits before it is
	// logged again (logFailure).
	journalRepeat = 15 * time.Minute
)

// The sync states of protocol.md's `sync` broadcast.
const (
	// StateSyncing: a turn that talks to the server is under way.
	StateSyncing = "syncing"
	// StateSynced: the server was last reached and answered.
	StateSynced = "synced"
	// StateOffline: the server could not be reached; changes wait in the queue.
	StateOffline = "offline"
	// StateSignInNeeded: no password, a sign-in gone, or the server refused the sign-in.
	StateSignInNeeded = "sign_in_needed"
	// StateError: any other failure.
	StateError = "error"
)

// Events is told what the daemon's clients hear of mail: ids and counts, never content.
type Events interface {
	// Mail is what changed in one folder here (added, changed and removed messages), the threads
	// of those messages (each named by its first message, as its wire id is), and the folder's
	// unread count after it.
	Mail(account model.AccountID, folder model.FolderID, added, changed, removed, threads []model.MessageID, unread int)
	// Folders is what changed in the account's folders: added, changed (renamed, moved or another
	// kind; a folder keeps its id) and removed.
	Folders(account model.AccountID, added, changed, removed []model.FolderID)
	// Sync is the account's state, how many changes wait to reach its server, and when its last
	// sync with the server ended (zero before the first), when any of them changes.
	Sync(account model.AccountID, state string, pending int, syncedAt time.Time)
	// MailAhead is what fetching ahead changed in one folder (rows whose facts a body fetched ahead
	// made known), their threads, and the folder's unread count: told joined with others of the
	// folder, unlike Mail, which is told at once.
	MailAhead(account model.AccountID, folder model.FolderID, changed, threads []model.MessageID, unread int)
	// Gone is an account no longer synced: nothing more is told of it.
	Gone(account model.AccountID)
	// Blocked is the account's blocked senders changed behind the owner (a flush brought in the
	// server's list): a list of them is read again.
	Blocked(account model.AccountID)
}

// SyncJournal is where each sync of an account is noted, by kind ("mail"), code ("" when it
// worked) and its failure's class (failure.Of).
type SyncJournal interface {
	NoteSync(account model.AccountID, kind string, code string, class model.FailureClass)
}

// CoordinatorConfig is what a Coordinator works with. Zero durations are the package's defaults.
type CoordinatorConfig struct {
	Store    *store.Store
	Accounts *accounts.Service
	// Locks is every account's turn; nil gives the coordinator its own.
	Locks       *accounts.Locks
	Events      Events
	Journal     Journal
	SyncJournal SyncJournal
	Now         func() time.Time
	// OneClick is the client a one-click unsubscribe POSTs through; nil is oneclick.Client().
	OneClick *http.Client
	// AutoRepliesChanged tells clients an account's automatic replies changed behind the owner (a
	// read from its server, a period's end); nil tells nobody.
	AutoRepliesChanged func(model.AccountID)
	IdleTimeout        time.Duration
	ActionDelay        time.Duration
	// BackoffMin and BackoffMax bound a failed watch's wait before it tries again.
	BackoffMin, BackoffMax time.Duration
	PollInterval           time.Duration
	// ReplayDeadline bounds how long a run's start waits for the queues' replay before the watch.
	ReplayDeadline time.Duration
	// SearchLimit is how long each account is given to answer a search on the servers.
	SearchLimit time.Duration
	// SearchWithin, when set (by tests), bounds each account's part of a search on the servers in
	// place of SearchLimit: the test ends it by hand, as the limit running out does (its error
	// context.DeadlineExceeded).
	SearchWithin func(context.Context) (context.Context, context.CancelFunc)
	// AheadClock, when set (by tests), times fetching ahead's sets and groups of writes in place of
	// time.Now (Config.aheadClock).
	AheadClock func() time.Time
	// idleTimer, when set (by tests), starts each IMAP IDLE's timers in place of time.AfterFunc
	// (Config.idleTimer).
	idleTimer func(d time.Duration, f func()) (stop func() bool)
	// waits are the IMAP servers' pauses (Config.waits).
	waits *retry.Waits
	// aheadTimer, when set (by tests), starts the wait after which fetching ahead a server paused
	// starts again, in place of time.AfterFunc.
	aheadTimer func(d time.Duration, f func()) (stop func() bool)
	// aheadJitter, when set (by tests), picks a number in [0, n) for a paused server's jitter in
	// place of rand.Int64N.
	aheadJitter func(n int64) int64
	// WatchInterval is how often the watch set's folders besides the Inbox are polled.
	WatchInterval time.Duration
	// Log takes codes and ids, never message text or secrets; nil logs nowhere.
	Log *slog.Logger
	// Companion syncs each account's calendars and contacts beside its mail, and the subscribed
	// calendars and reminders; nil syncs mail alone.
	Companion Companion
	// ClockInterval is how often the companion looks at the clock once started.
	ClockInterval time.Duration
	// After, when set (by tests), starts the coordinator's waits of each kind in place of
	// time.After: the test fires them by hand.
	After func(kind Pace, d time.Duration) <-chan time.Time
	// Protections are the build's ways of protecting mail, asked when mail is opened, indexed,
	// written, saved and sent; nil is none (the open build).
	Protections *Protections
	// GraphBase is where an account's provider has its Graph ("https://…/v1.0/"), for an account
	// whose mail comes over Graph; nil or "" is none.
	GraphBase func(model.Account) string
	// Board is where each piece of background work is put while it runs (protocol.md's
	// activity); nil gives the coordinator one that tells no one.
	Board *activity.Board
	// Budget is how many connections each IMAP account may have open: PhoneBudget for an engine
	// linked in a phone app; zero is DaemonBudget.
	Budget Budget
	// SievePort is where an account's ManageSieve listens on its IMAP host; nil is ManageSievePort.
	SievePort func(model.Account) uint16
	// Reserved are the names of folders the build keeps for itself at the top of a mailbox: a
	// folder so named (case aside) is never listed, over any protocol. Nil reserves none.
	Reserved []string
	// AfterRefresh are run, each in turn, for every account a refresh (RefreshAll,
	// RefreshAccounts with mail) brought in step, once it is done; nil runs none.
	AfterRefresh []func(context.Context, model.AccountID)
	// batch and batchPiece, when set (by tests), are every syncer's (Config's); zero is the usual.
	batch, batchPiece int
	// shape, when set (by tests), changes every syncer's Config as it is made: the seams a test sets
	// beside batch (indexPage, jmapWindow, renumberPage and the like).
	shape func(*Config)
}

// OlderMail is what a look for older mail found.
type OlderMail int

const (
	// OlderNoneLeft: nothing older is on the servers asked.
	OlderNoneLeft OlderMail = iota
	// OlderMore: at least one of them has more.
	OlderMore
	// OlderFailed: none had more, and at least one could not be asked.
	OlderFailed
)

// Scope is what a list shows: one folder, or every account's Inbox.
type Scope struct {
	folder model.FolderID
	all    bool
}

// AllInboxes is every account's Inbox.
func AllInboxes() Scope { return Scope{all: true} }

// InFolder is one folder.
func InFolder(f model.FolderID) Scope { return Scope{folder: f} }

// Coordinator keeps every account of the store in step: each account's Inbox watched (IDLE) and
// its other folders polled once started, a refresh of everything on request, the queue sent soon
// after each change, bodies, older mail and server search on request. What each account last
// failed with is kept, and told through Events when it changes.
type Coordinator struct {
	cfg CoordinatorConfig
	// unsubscribing is the turn unsubscribes take, so a list is left once however many ask.
	unsubscribing sync.Mutex
	log           *slog.Logger
	wg            sync.WaitGroup
	poke          chan struct{}
	// opened keeps the last messages read whole (whole).
	opened openedCache
	// attachedRead keeps the last attached messages read (attached).
	attachedRead attachedCache

	mu   sync.Mutex
	run  context.Context // set once started
	stop context.CancelFunc
	// stopped ends at Stop, run or none: background work begun outside a run (a whole message
	// after an open shown from its parts) ends with it.
	stopped context.Context
	stopAll context.CancelFunc
	// watching: the queues are replayed, and every account's Inbox is watched from now on.
	watching bool
	// owing is the owed rests being paid now (payRest), by their ids.
	owing map[int64]bool
	// parent is the context Start was given, which a Resume runs under again; paused is a run
	// ended by Pause, and drained closes once its goroutines have ended.
	parent  context.Context
	paused  bool
	drained chan struct{}
	// resuming is a Resume that answered while the paused run still drained: the next run begins
	// once it has (resumeOnceDrained), unless a Pause or Stop comes first.
	resuming bool
	// netChanged is a network change told while a run starts, before its watch: applied once the
	// watch begins (#308).
	netChanged bool
	// counting, during RefreshOnce, is the messages each account's Inbox gained.
	counting map[model.AccountID]int
	entries  map[model.AccountID]*entry
	// lastErrors is each account's last failure, cleared when it next succeeds.
	lastErrors map[model.AccountID]*SyncError
	// unreachable counts the failures to reach each account's servers in a row.
	unreachable map[model.AccountID]int
	// comingBack is the accounts whose sync a server still asked to wait past the client\'s own
	// tries, each with a goroutine syncing it again (comeBack); they are not told as synced.
	comingBack map[model.AccountID]bool
	// tellMu orders the sync states told, so the last told is the last decided.
	tellMu sync.Mutex
	// told is each account's state and pending count as last told.
	told map[model.AccountID]told
	// syncedAt is when each account's last sync with the server ended.
	syncedAt map[model.AccountID]time.Time
	// settled is each account's last state other than syncing.
	settled map[model.AccountID]string
	// turns is how many turns of each account run (begin to record): it is told syncing while
	// any does.
	turns map[model.AccountID]int
	// looked is each account's folders synced in this process, by the UIDVALIDITY they were
	// synced under: until then a folder's mail is there to be seen, not added.
	looked map[model.AccountID]map[model.FolderID]uint32
	// failLogged is each account's part's last failure logged and when (logFailure);
	// failedInRow counts each account's failures since it last synced; begunAt is when each
	// account's turns now running began.
	failLogged  map[logKey]note
	failedInRow map[model.AccountID]int
	begunAt     map[model.AccountID]time.Time
	// kicks is the latest cue to send each account's queue; an earlier one that wakes finds
	// itself replaced and leaves the sending to it.
	kicks map[model.AccountID]int
	// wakes is each account's earliest held send's release time a wait is set for (wakeHeld).
	wakes map[model.AccountID]time.Time
	// behind is the accounts whose calendars are being synced for being behind the server's
	// (calendarsBehind).
	behind map[model.AccountID]bool
	// prefetching is the accounts whose bodies are being fetched ahead, prefetchAgain those cued
	// again meanwhile (prefetchSoon).
	prefetching, prefetchAgain map[model.AccountID]bool
	// refused is each account's messages whose bodies the server refused, and until when they are
	// not asked for again.
	refused map[model.AccountID]map[model.MessageID]time.Time
	// bodyBytes is what the bodies held come to, every account's (setBodyBytes), with how many
	// bodies were added since it was read and whether mail was taken away since.
	bodyBytes        int64
	bodyBytesAdds    int
	bodyBytesDeleted bool
	// bodyBytesAdded is every byte added to bodyBytes, for a read that ran meanwhile.
	bodyBytesAdded int64
	// countMu keeps a read of the bodies held (readBodyBytes) from coming between a drop and its
	// count (dropFor).
	countMu sync.RWMutex
	// unfitPauses is how many times in a row each account paused for unfit mail.
	unfitPauses map[model.AccountID]int
	// sendHolds are each account's sending held for the owner (sendHold), kept across its
	// syncers and lifted when the owner acts.
	sendHolds map[model.AccountID]*sendHold
	// metered: the system said the connection is metered (SetMetered).
	metered bool
	// aheadPaused is until when each account's bodies are not fetched ahead, after a pass the
	// server stopped.
	aheadPaused map[model.AccountID]time.Time
	// aheadRestart stops the wait after which each paused account's fetching ahead starts again.
	aheadRestart map[model.AccountID]func() bool
	// aheadBackoff is each account's pause after its server stopped a pass (pauseAhead), started over
	// by a body fetched.
	aheadBackoff *retry.Waits
	// aheadSignIn is each account whose server refused its sign-in while fetching ahead: nothing is
	// fetched ahead, nor tried again on a timer, until a sync of it goes through.
	aheadSignIn map[model.AccountID]bool
	// holds is each account whose mail waits for the owner (holdOf): its server refused its
	// sign-in, its organization blocks its mail, or it cannot be reached safely. The watch, the
	// poll and the background passes ask it nothing until the owner acts (AccountsChanged) or a
	// sync of it goes through, when its hold is lifted. Signing in again and again with what the
	// server refused can get the account or the address blocked (fail2ban, Microsoft's lockout),
	// and asking again what only the owner can settle changes nothing.
	holds map[model.AccountID]*mailHold
	// acted counts, per account, the owner's acts on it (AccountsChanged) and the holds lifted by a
	// sync that went through: a refusal ending a turn begun before the count moved (turn) was tried
	// with what has since been put right, so it holds nothing (end). A sync that lifts nothing
	// counts nothing, so a refusal met beside a session still signed in holds as ever.
	acted map[model.AccountID]uint64
	// aheadNoted is each account whose fetching ahead was noted as going through this run, since
	// its last failure noted (resumeAhead).
	aheadNoted map[model.AccountID]bool
	// aheadTurns is each server's turn at fetching ahead (aheadServer): one account at a time.
	aheadTurns map[string]chan struct{}
	// afterPrefetch, when set (by tests), runs after each pass of fetching ahead an account's bodies.
	afterPrefetch func(model.AccountID)
	// afterDecide, when set (by tests), runs after each decision of the accounts' protocols
	// (decideProtocols) has asked what it asks.
	afterDecide func()
	// reconciled counts the times the syncers were brought in step with the store's accounts.
	reconciled uint64
	// afterAccountsRead, when set (by tests), runs in current once the store's accounts are read,
	// before the syncers are brought in step with them.
	afterAccountsRead func(context.Context)
	// backoff, when set (by tests), is the wait of a failed watch before it tries again, in place
	// of a timer: a test sees each wait asked for and ends it by hand.
	backoff func(time.Duration) <-chan time.Time
	// shown is each account's folder on screen (Show), shownSynced when one synced when opened was
	// last synced for being shown; listing counts each account's syncs of every list under way.
	shown map[model.AccountID]model.FolderID
	// wholeComing are the messages shown from their parts whose whole bodies are being fetched.
	wholeComing map[model.MessageID]bool
	shownSynced map[model.AccountID]time.Time
	listing     map[model.AccountID]int
	// yields is each account's channel closed when fetching ahead is to give way (aheadYield).
	yields map[model.AccountID]chan struct{}
	// aheadSpent is what fetching ahead took from each account today, against its server's
	// allowance; aheadWaits the pieces on the board of fetching ahead waiting for its pause to end.
	aheadSpent map[model.AccountID]daySpent
	aheadWaits map[model.AccountID]*activity.Piece
	// refusals is how many syncs in a row, spread in time, JMAP refused each account over it
	// (noteRefusal);
	// moving lets one account at a time move between protocols (moveProtocol).
	refusals map[model.AccountID]refusalCount
	moving   sync.Mutex
	// moves are the moves under way that refusals started (noteRefusal).
	moves sync.WaitGroup
	// probed is the accounts whose servers were asked in this process which protocol they offer.
	probed map[model.AccountID]bool
	// remailed is the accounts pointed at another mailbox since AccountsChanged last decided them:
	// each is decided as at an add.
	remailed map[model.AccountID]bool
	// blocks is the accounts' blocked senders.
	blocks *Blocks
	// autoReplies is the accounts' automatic replies.
	autoReplies *AutoReplies
}

type entry struct {
	account    model.Account
	syncer     mailSyncer
	stopWatch  context.CancelFunc
	retirement bool
}

type told struct {
	state   string
	pending int
	synced  time.Time
}

type note struct {
	code string
	at   time.Time
}

// NewCoordinator is a coordinator of c's store, not started.
func NewCoordinator(c CoordinatorConfig) *Coordinator {
	if c.Locks == nil {
		c.Locks = &accounts.Locks{}
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	c.ActionDelay = cmp.Or(c.ActionDelay, ActionDelay)
	c.BackoffMin = cmp.Or(c.BackoffMin, BackoffMin)
	c.BackoffMax = max(cmp.Or(c.BackoffMax, BackoffMax), c.BackoffMin)
	c.PollInterval = cmp.Or(c.PollInterval, PollInterval)
	c.ReplayDeadline = cmp.Or(c.ReplayDeadline, ReplayDeadline)
	c.SearchLimit = cmp.Or(c.SearchLimit, SearchLimit)
	c.WatchInterval = cmp.Or(c.WatchInterval, WatchInterval)
	c.ClockInterval = cmp.Or(c.ClockInterval, ClockInterval)
	if c.Board == nil {
		c.Board = activity.New(c.Now, nil, nil)
	}
	log := c.Log
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	stopped, stopAll := context.WithCancel(context.Background())
	c2 := &Coordinator{
		cfg: c, log: log, poke: make(chan struct{}, 1), stopped: stopped, stopAll: stopAll,
		entries: map[model.AccountID]*entry{}, lastErrors: map[model.AccountID]*SyncError{},
		unreachable: map[model.AccountID]int{}, comingBack: map[model.AccountID]bool{}, told: map[model.AccountID]told{}, syncedAt: map[model.AccountID]time.Time{},
		settled: map[model.AccountID]string{}, turns: map[model.AccountID]int{}, looked: map[model.AccountID]map[model.FolderID]uint32{},
		failLogged: map[logKey]note{}, failedInRow: map[model.AccountID]int{},
		begunAt: map[model.AccountID]time.Time{}, kicks: map[model.AccountID]int{}, wakes: map[model.AccountID]time.Time{}, behind: map[model.AccountID]bool{},
		prefetching: map[model.AccountID]bool{}, prefetchAgain: map[model.AccountID]bool{},
		refused: map[model.AccountID]map[model.MessageID]time.Time{}, aheadPaused: map[model.AccountID]time.Time{},
		aheadRestart: map[model.AccountID]func() bool{}, aheadBackoff: &retry.Waits{Jitter: c.aheadJitter, Now: c.Now}, aheadSignIn: map[model.AccountID]bool{}, holds: map[model.AccountID]*mailHold{}, acted: map[model.AccountID]uint64{}, aheadNoted: map[model.AccountID]bool{}, aheadTurns: map[string]chan struct{}{},
		unfitPauses: map[model.AccountID]int{}, sendHolds: map[model.AccountID]*sendHold{}, shown: map[model.AccountID]model.FolderID{},
		shownSynced: map[model.AccountID]time.Time{}, wholeComing: map[model.MessageID]bool{}, listing: map[model.AccountID]int{},
		yields: map[model.AccountID]chan struct{}{}, aheadSpent: map[model.AccountID]daySpent{},
		aheadWaits: map[model.AccountID]*activity.Piece{}, refusals: map[model.AccountID]refusalCount{},
		probed: map[model.AccountID]bool{}, remailed: map[model.AccountID]bool{}, owing: map[int64]bool{},
	}
	c2.blocks = newBlocks(c2)
	c2.autoReplies = newAutoReplies(c2)
	return c2
}

// ErrStarted is a second Start.
var ErrStarted = errors.New("mail: the coordinator is already started")

// Start begins the run and answers at once. Behind it, the run replays every account's queue
// (what was queued before the daemon stopped), every account at once, then, until ctx ends,
// watches each account's Inbox and polls every folder, the first time at once; a queue that fails
// is recorded and logged, not fatal.
func (c *Coordinator) Start(ctx context.Context) error {
	c.mu.Lock()
	if c.run != nil || c.paused {
		c.mu.Unlock()
		return ErrStarted
	}
	c.parent = ctx
	c.mu.Unlock()
	return c.startRun(ctx)
}

// startRun starts a run under ctx: Start's work, and Resume's again after a Pause. It answers at
// once: the run's start (the wake, the queues' replay, then the watch) goes on behind it, so the
// owner's commands never wait for a server (#300). A pause or the stop ends it like the rest of the
// run's work.
func (c *Coordinator) startRun(ctx context.Context) error {
	// Each account's syncer is there before the answer (the store's accounts, no server): an
	// owner's change right after it finds its account.
	c.current(ctx)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.runUnder(ctx)
	return nil
}

// runUnder starts startRun's run under ctx. With c.mu held.
func (c *Coordinator) runUnder(ctx context.Context) {
	run, stop := context.WithCancel(ctx)
	c.run, c.stop = run, stop
	// The waits of the run before ended with it: a held send met now sets its own.
	clear(c.wakes)
	// Under c.mu: a Pause or Stop after this either waits for these or ended the run they start.
	// The run's connections close when it ends, however far its start got.
	c.wg.Go(func() {
		<-run.Done()
		c.mu.Lock()
		syncers := make([]mailSyncer, 0, len(c.entries))
		for _, e := range c.entries {
			syncers = append(syncers, e.syncer)
		}
		c.mu.Unlock()
		for _, s := range syncers {
			s.Disconnect()
		}
	})
	c.wg.Go(func() { c.beginRun(run) })
}

// beginRun is a run's start, in order: each owner's connection first, the queues, what is owed, then
// the watch, the poll and the run's other work. A run ended meanwhile begins nothing more.
func (c *Coordinator) beginRun(run context.Context) {
	c.wake(run)
	c.replay(run)
	// What the owner's changes still owe (a pause or the engine's end cut them short) goes on.
	c.payOwed(run)
	c.mu.Lock()
	if run.Err() != nil || c.run != run {
		c.mu.Unlock()
		return
	}
	c.watching = true
	changed := c.netChanged
	c.netChanged = false
	if !changed {
		c.watchNew()
	}
	c.mu.Unlock()
	if changed {
		// The connections the wake and the replay opened may be on the old network: the change
		// starts them again, and the watch with them.
		c.NetworkChanged()
	}
	// Which protocol each account's mail comes over is decided again at each start.
	c.decideProtocols(nil)
	c.wg.Go(func() { c.poll(run) })
	c.wg.Go(func() { c.watchSet(run) })
	// Decrypted mail is never stored decrypted: what is still held plain, or cannot be opened with
	// this device's key, is settled behind the sync.
	c.wg.Go(func() { c.seal(run) })
	if c.cfg.Companion != nil {
		c.wg.Go(func() { c.clock(run) })
	}
}

// seal runs the sealing job and logs what failed in it, with the step: decrypted mail it could
// not store encrypted stays plain on disk until the next start.
func (c *Coordinator) seal(ctx context.Context) {
	if err := RunSealing(ctx, c.cfg.Store, c.cfg.Protections); err != nil {
		c.log.Warn("sealing failed", "error", err.Error())
	}
}

// waker is a syncer whose first connection after a wake is the owner's (IMAP's broker).
type waker interface {
	Wake(ctx context.Context, shown model.FolderID)
}

// wakeWait bounds how long a wake waits for the owner's connections before the queues and the
// watch open theirs (and the replay's deadline, when shorter): a server that does not answer holds
// up nothing past it.
const wakeWait = 10 * time.Second

// wake opens each account's owner's connection first, with its folder on screen selected (the
// Inbox when none is), every account at once: the first open after a wake pays one connection's
// setup and no queue.
func (c *Coordinator) wake(run context.Context) {
	ctx, cancel := context.WithTimeout(run, min(wakeWait, c.cfg.ReplayDeadline))
	defer cancel()
	var wg sync.WaitGroup
	for id, s := range c.current(run) {
		w, ok := s.(waker)
		if _, held := c.heldFor(id); !ok || held {
			continue
		}
		shown, _ := c.ShownFolder(id)
		wg.Go(func() { w.Wake(ctx, shown) })
	}
	wg.Wait()
}

// replay sends every account's queue, all at once, and waits for them until ReplayDeadline. A
// replay still under way then goes on without being waited for (a command already sent is not cut
// short), and the watch waits its turn behind it.
func (c *Coordinator) replay(run context.Context) {
	syncers := c.current(run)
	for id := range syncers {
		if _, held := c.heldFor(id); held {
			// Its queue waits for the owner: sending it would sign in with what was refused.
			delete(syncers, id)
		}
	}
	ended := make(chan struct{}, len(syncers))
	for id, s := range syncers {
		c.wg.Go(func() {
			defer func() { ended <- struct{}{} }()
			if err := c.runQueue(run, id, s); err != nil {
				c.log.Warn("queue on start", "account", string(id), "code", asSync(err).Code())
			}
		})
	}
	deadline := time.NewTimer(c.cfg.ReplayDeadline)
	defer deadline.Stop()
	for range syncers {
		select {
		case <-ended:
		case <-deadline.C:
			return
		case <-run.Done():
			return
		}
	}
}

// Stop ends what Start began and waits for it; a coordinator never started stops at once.
func (c *Coordinator) Stop() {
	c.mu.Lock()
	stop := c.stop
	c.mu.Unlock()
	if stop != nil {
		stop()
	}
	// Under c.mu: work added under it (goOwn, Later) either is counted before the wait or sees
	// the end and is not begun.
	c.mu.Lock()
	c.stopAll()
	if c.stop != nil {
		// A run a Resume began meanwhile, once its paused run had drained (resumeOnceDrained):
		// none begins after stopAll.
		c.stop()
	}
	// No paused account's fetching ahead is started again after the end.
	for id, stop := range c.aheadRestart {
		stop()
		delete(c.aheadRestart, id)
	}
	c.mu.Unlock()
	c.Wait()
}

// goOwn runs work in the background as the coordinator's own, which Pause and Stop wait for, and
// answers true; while Stop or a Pause waits for that work it begins nothing and answers false, so
// nothing is added to a WaitGroup being waited out.
func (c *Coordinator) goOwn(work func()) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.mayBegin() {
		return false
	}
	c.wg.Go(work)
	return true
}

// mayBegin is whether background work may begin now: not once Stop began, nor while a Pause
// waits for the run to drain. With c.mu held.
func (c *Coordinator) mayBegin() bool {
	if c.stopped.Err() != nil {
		return false
	}
	if c.paused && c.drained != nil {
		select {
		case <-c.drained:
		default:
			return false
		}
	}
	return true
}

// Wait waits for every goroutine of the coordinator, which end once Start's ctx has ended.
func (c *Coordinator) Wait() { c.wg.Wait() }

// AccountsChanged brings the syncers in step with the store's accounts: a new account is synced
// and watched, a removed one stopped at once, one whose servers or user changed gets a new
// syncer (sharing the account's turn, so it waits for the old one's operation, which is
// stopped), and any other change is handed to the syncer there is.
func (c *Coordinator) AccountsChanged(ctx context.Context) error {
	ctx = model.BackgroundOf(ctx)
	if _, err := c.cfg.Store.Accounts(ctx); err != nil {
		return storeErr(err)
	}
	c.mu.Lock()
	known := map[model.AccountID]bool{}
	for id := range c.entries {
		known[id] = true
	}
	// The owner acted on the accounts (an edit, a password, a sign-in, a setup brought in): a
	// refused sign-in is tried again, once, and so are calendars and contacts held for theirs.
	for id := range c.entries {
		c.acted[id]++
		c.release(id)
	}
	for _, h := range c.sendHolds {
		h.lift()
	}
	held := slices.Collect(maps.Keys(c.entries))
	c.mu.Unlock()
	if comp := c.cfg.Companion; comp != nil {
		for _, id := range held {
			comp.Release(id)
		}
	}
	added := map[model.AccountID]bool{}
	for id := range c.current(ctx) {
		if !known[id] {
			added[id] = true
		}
	}
	c.mu.Lock()
	for id := range c.remailed {
		if _, ok := c.entries[id]; ok {
			added[id] = true
		}
	}
	clear(c.remailed)
	c.mu.Unlock()
	// An account added, or pointed at another mailbox, has its server asked which protocol it
	// offers; any other moves where its Use JMAP now calls for it.
	c.decideProtocols(added)
	c.pokePoll()
	return nil
}

// Syncer is the account's syncer, for the queue and the commands.
func (c *Coordinator) Syncer(id model.AccountID) (mailSyncer, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[id]
	if !ok {
		return nil, false
	}
	return e.syncer, true
}

// Board is where the coordinator puts its work, for a composition that adds its own.
func (c *Coordinator) Board() *activity.Board { return c.cfg.Board }

// Queue is the owner's changes on their way to the servers: each change queued is sent after
// ActionDelay, with whatever else is queued by then.
func (c *Coordinator) Queue() *Queue {
	return &Queue{Store: c.cfg.Store, Syncers: c, Changed: c.Changed, Mail: c.mailChanged}
}

// LastError is what the account last failed with, nil when it has not or has since succeeded.
func (c *Coordinator) LastError(id model.AccountID) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.lastErrors[id]; ok {
		return e
	}
	return nil
}

// Pace is a kind of wait the coordinator makes between two runs of its work.
type Pace int

const (
	// PaceAction is ActionDelay, from a change queued to its queue sent.
	PaceAction Pace = iota
	// PacePoll is PollInterval, between two refreshes of everything.
	PacePoll
	// PaceWatch is WatchInterval, between two passes of the watch set's polling.
	PaceWatch
	// PaceClock is ClockInterval, between two looks at the clock.
	PaceClock
	// PaceHold is a held send's wait, from its run of the queue to its release time (Undo send).
	PaceHold
)

// after fires once the wait of kind k, d long, has passed (CoordinatorConfig.After).
func (c *Coordinator) after(k Pace, d time.Duration) <-chan time.Time {
	if c.cfg.After != nil {
		return c.cfg.After(k, d)
	}
	return time.After(d)
}

// Changed is the cue that a change was queued for the account: its queue is sent ActionDelay
// from now, with whatever else is queued by then. Before Start it does nothing (Start sends it).
func (c *Coordinator) Changed(id model.AccountID) {
	c.mu.Lock()
	run := c.run
	if run == nil || run.Err() != nil {
		c.mu.Unlock()
		return
	}
	c.kicks[id]++
	turn := c.kicks[id]
	// The queue grew: told once the cue is set.
	defer c.tell(run, id, "")
	defer c.mu.Unlock()
	// Under c.mu: the goroutine that ends the coordinator takes it last, so this never adds to
	// a WaitGroup already waited out.
	c.wg.Go(func() {
		select {
		case <-run.Done():
			return
		case <-c.after(PaceAction, c.cfg.ActionDelay):
		}
		c.mu.Lock()
		e, ok := c.entries[id]
		current := ok && c.kicks[id] == turn
		c.mu.Unlock()
		if !current {
			return
		}
		c.sendQueue(run, id, e.syncer)
	})
}

// wakeHeld runs the account's queue at until, a held send's release time: one wait per account,
// for the earliest asked. A wait already set for that time or before stands; the run it starts sets
// the next. Before Start, and once the run ends, it does nothing.
func (c *Coordinator) wakeHeld(id model.AccountID, until time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	run := c.run
	if run == nil || run.Err() != nil {
		return
	}
	if at, ok := c.wakes[id]; ok && !at.After(until) {
		return
	}
	c.wakes[id] = until
	d := max(until.Sub(c.cfg.Now()), 0)
	// Under c.mu, as Changed's.
	c.wg.Go(func() {
		select {
		case <-run.Done():
			return
		case <-c.after(PaceHold, d):
		}
		c.mu.Lock()
		if at, ok := c.wakes[id]; ok && at.Equal(until) {
			delete(c.wakes, id)
		}
		c.mu.Unlock()
		c.Changed(id)
	})
}

// Later runs work in the background, apart from ctx's end, for a command that answers before
// the work it started is done (a refresh that does not wait): as background work, on the
// coordinator's run once started (Pause ends it), and ended at Stop. While paused nothing is
// begun: no work runs outside a run, and nothing is added to what a pause waits for. It answers
// whether work was begun.
func (c *Coordinator) Later(ctx context.Context, work func(context.Context)) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stopped.Err() != nil || c.paused {
		return false
	}
	later, cancel := context.WithCancel(model.BackgroundOf(context.WithoutCancel(ctx)))
	ends := []context.Context{c.stopped}
	if c.run != nil {
		ends = append(ends, c.run)
	}
	// Under c.mu: the goroutine that ends the coordinator takes it last, so this never adds to a
	// WaitGroup already waited out.
	c.wg.Go(func() {
		defer cancel()
		for _, end := range ends {
			defer context.AfterFunc(end, cancel)()
		}
		work(later)
	})
	return true
}

// RefreshAll brings every account in step, all at once: its folders, then every folder's
// messages, Sent first (so the Inbox is sorted knowing whom the owner writes to), then its
// contacts and calendars; beside them the subscribed calendars, which belong to no account. On a
// new day the events are laid out again first, and the reminders are planned once everything is
// in. A ctx that ends stops before the next folder, and what the account last failed with stays.
func (c *Coordinator) RefreshAll(ctx context.Context) {
	c.refreshAll(ctx, false)
}

// refreshAll is RefreshAll; background is the poll's own pass, which leaves an account held for
// its sign-in alone.
func (c *Coordinator) refreshAll(ctx context.Context, background bool) {
	ctx = model.BackgroundOf(ctx)
	if background {
		// Nobody waits for the poll: its requests are spaced on a server that asked to wait.
		ctx = retry.Paced(ctx)
	}
	comp := c.cfg.Companion
	if comp != nil {
		comp.Tick(ctx)
	}
	var wg sync.WaitGroup
	if comp != nil {
		// A slow published calendar holds up no account.
		wg.Go(func() { comp.RefreshShared(ctx) })
	}
	for id, s := range c.current(ctx) {
		if _, held := c.heldFor(id); background && held {
			continue
		}
		if !background {
			// The owner's own sync: their sending held is tried again, and their calendars and
			// contacts held are asked again too.
			c.liftSendHold(id)
			if comp != nil {
				comp.Release(id)
			}
		}
		wg.Go(func() {
			t := c.begin(ctx, id)
			err := c.refresh(ctx, id, s)
			c.journalSync(ctx, id, err)
			if comp != nil && ctx.Err() == nil {
				// Only the first failure is recorded; a later one is logged.
				derr := comp.Refresh(ctx, s.Account())
				if err == nil {
					err = derr
				} else if derr != nil {
					c.logFailure(id, asSync(derr), 0)
				}
			}
			c.end(ctx, t, err)
			accountDone(ctx, id, err)
			c.afterRefresh(ctx, id)
		})
	}
	// An account turned off here syncs no mail, but what its hooks carry (the setup) still goes.
	for id := range c.offHere(ctx) {
		c.afterRefresh(ctx, id)
	}
	wg.Wait()
	if comp != nil && ctx.Err() == nil {
		comp.Replan(ctx)
	}
}

// refresh is one account's folders, then every folder's messages; the first failure.
func (c *Coordinator) refresh(ctx context.Context, id model.AccountID, s mailSyncer) error {
	return c.refreshIn(ctx, id, s, []model.FolderKind{model.FolderSent, model.FolderInbox, model.FolderDrafts})
}

// refreshInboxFirst is refresh with the Inbox first, for a background pass's short time.
func (c *Coordinator) refreshInboxFirst(ctx context.Context, id model.AccountID, s mailSyncer) error {
	return c.refreshIn(ctx, id, s, []model.FolderKind{model.FolderInbox, model.FolderSent, model.FolderDrafts})
}

// refreshAlerting brings the account's Inbox in step, then each folder whose new mail alerts
// (store.AlertFolders), and no other folder; the folders are found first while no Inbox is known.
// It answers the folders it brought in step, the Inbox first.
func (c *Coordinator) refreshAlerting(ctx context.Context, id model.AccountID, s mailSyncer) ([]model.FolderID, error) {
	inbox := func() (model.Folder, bool, error) {
		folders, err := c.cfg.Store.Folders(ctx, id)
		if err != nil {
			return model.Folder{}, false, storeErr(err)
		}
		i := slices.IndexFunc(folders, func(f model.Folder) bool { return f.Kind == model.FolderInbox })
		if i < 0 {
			return model.Folder{}, false, nil
		}
		return folders[i], true, nil
	}
	f, ok, err := inbox()
	if err != nil {
		return nil, err
	}
	if !ok {
		if err := c.syncFolderList(ctx, id, s); err != nil {
			return nil, err
		}
		if f, ok, err = inbox(); err != nil || !ok {
			return nil, err
		}
	}
	if err := c.syncFolder(ctx, id, s, f); err != nil {
		return nil, err
	}
	synced := []model.FolderID{f.ID}
	alerting, err := c.cfg.Store.AlertFolders(ctx, id)
	if err != nil {
		return synced, storeErr(err)
	}
	// One folder failing (gone from the server, refused) costs the others nothing: the first
	// failure is answered once every folder had its turn.
	var failed error
	for _, fid := range alerting {
		if ctx.Err() != nil {
			return synced, ctx.Err()
		}
		folder, err := c.cfg.Store.Folder(ctx, fid)
		if errors.Is(err, store.ErrNoSuchFolder) {
			continue
		}
		if err != nil {
			return synced, storeErr(err)
		}
		if err := c.syncFolder(ctx, id, s, folder); err != nil {
			failed = cmp.Or(failed, err)
			continue
		}
		synced = append(synced, fid)
	}
	return synced, failed
}

// refreshIn is refresh with the folders of order's kinds first, in that order: of the folders kept
// up to date, and the folder on screen first when one is shown (whatever its mode, but not one
// never synced); a view of all mail (\All) last. Fetching ahead fetches only the folder on
// screen's bodies until every list is in, then the rest.
func (c *Coordinator) refreshIn(ctx context.Context, id model.AccountID, s mailSyncer, order []model.FolderKind) error {
	if ctx.Err() != nil {
		return nil
	}
	c.mu.Lock()
	c.listing[id]++
	shown, isShown := c.shown[id]
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		c.listing[id]--
		if c.listing[id] <= 0 {
			delete(c.listing, id)
		}
		c.mu.Unlock()
		c.prefetchSoon(id)
		// Blocked senders that did not reach the server are tried again with each sync.
		c.blocks.flushDue(context.WithoutCancel(ctx), id)
		c.autoReplies.flushDue(context.WithoutCancel(ctx), id)
	}()
	if err := c.syncFolderList(ctx, id, s); err != nil {
		return err
	}
	all, err := c.cfg.Store.Folders(ctx, id)
	if err != nil {
		return storeErr(err)
	}
	folders := make([]model.Folder, 0, len(all))
	views := map[model.FolderID]bool{}
	for _, f := range all {
		mode, err := c.cfg.Store.FolderSyncMode(ctx, f.ID)
		if err != nil || mode == store.ModeNone || mode != store.ModeKept && !(isShown && f.ID == shown) {
			continue
		}
		if v, err := c.cfg.Store.IsView(ctx, f.ID); err == nil && v {
			views[f.ID] = true
		}
		folders = append(folders, f)
	}
	rank := func(f model.Folder) int {
		switch {
		case isShown && f.ID == shown:
			return -1
		case views[f.ID]:
			return len(order) + 1
		}
		if i := slices.Index(order, f.Kind); i >= 0 {
			return i
		}
		return len(order)
	}
	slices.SortStableFunc(folders, func(a, b model.Folder) int { return rank(a) - rank(b) })
	var first error
	for _, f := range folders {
		if ctx.Err() != nil {
			break
		}
		err := c.syncFolder(ctx, id, s, f)
		if err == nil {
			continue
		}
		if first == nil {
			first = err
		}
		if breaks(err) {
			break
		}
	}
	return first
}

// syncFolderList brings the account's folder list in step, as a piece of work on the board.
func (c *Coordinator) syncFolderList(ctx context.Context, id model.AccountID, s mailSyncer) error {
	piece := c.cfg.Board.StartIn(id, activity.KindSync, activity.AreaFolders)
	err := s.SyncFolders(withPiece(ctx, piece))
	piece.End(endReason(ctx, err), 0, 0)
	return err
}

// syncFolder syncs one folder; from then on, mail that comes to it is told as added. The Inbox's
// new invitations get their bodies with it, and the window's bodies are fetched ahead after it.
func (c *Coordinator) syncFolder(ctx context.Context, id model.AccountID, s mailSyncer, f model.Folder) error {
	return c.syncFolderOn(ctx, id, s, f, c.cfg.Board.Start(id, activity.KindSync, f.ID))
}

// syncFolderOn is syncFolder told on the board as piece.
func (c *Coordinator) syncFolderOn(ctx context.Context, id model.AccountID, s mailSyncer, f model.Folder, piece *activity.Piece) error {
	err := s.SyncFolder(withPiece(ctx, piece), f.ID)
	endPiece(ctx, piece, err, 0, 0)
	// A refusal of a queued change leaves the folder synced: its invitations are taken all the same.
	// Any other failure ended the sync before the folder was through (a sign-in, a lost connection,
	// a throttle): the server is not asked for more now, the next sync takes the invitations.
	var refusal *queueRefusal
	if err == nil || ctx.Err() == nil && errors.As(err, &refusal) {
		c.takeNewInvitations(ctx, s, f)
		c.prefetchSoon(id)
	}
	if now, ferr := c.cfg.Store.Folder(ctx, f.ID); ferr == nil && now.UIDValidity != 0 {
		c.mu.Lock()
		if looked, ok := c.looked[id]; ok {
			looked[f.ID] = now.UIDValidity
		}
		c.mu.Unlock()
	}
	return err
}

// runQueue sends the account's queue when something waits in it (a turn that talks to the
// server), and records how it went; nothing queued is no turn and tells nothing.
func (c *Coordinator) runQueue(ctx context.Context, id model.AccountID, s mailSyncer) error {
	// Blocked senders not yet on the server go behind the queue, whether or not it holds anything.
	c.blocks.flushDue(ctx, id)
	c.autoReplies.flushDue(ctx, id)
	if n, err := c.cfg.Store.PendingCount(ctx, id); err == nil && n == 0 {
		return nil
	}
	t := c.begin(ctx, id)
	err := c.sendActions(ctx, id, s)
	c.end(ctx, t, err)
	return err
}

// sendActions runs the account's queue as a piece of work on the board, counting the changes it
// sent.
func (c *Coordinator) sendActions(ctx context.Context, id model.AccountID, s mailSyncer) error {
	before, _ := c.cfg.Store.PendingCount(ctx, id)
	piece := c.cfg.Board.Start(id, activity.KindQueue, 0)
	piece.Progress(0, before)
	err := s.RunActions(withPiece(ctx, piece))
	after, aerr := c.cfg.Store.PendingCount(context.WithoutCancel(ctx), id)
	sent := 0
	if aerr == nil {
		sent = max(0, before-after)
	}
	endPiece(ctx, piece, err, sent, 0)
	return err
}

// RefreshShown brings what a list shows in step, the accounts at once, and nothing else, so it
// ends quickly: as the owner's own work, before the background's, the one sync that is
// (model.ShownSync). Each account's failure, or its success, is recorded.
func (c *Coordinator) RefreshShown(ctx context.Context, scope Scope) {
	ctx = model.ShownSync(ctx)
	var wg sync.WaitGroup
	for _, t := range c.targets(ctx, scope) {
		wg.Go(func() {
			begun := c.begin(ctx, t.account)
			c.end(ctx, begun, c.syncFolder(ctx, t.account, t.syncer, t.folder))
		})
	}
	wg.Wait()
}

// FetchOlder brings in older mail for the list in view: the folder, or every account's Inbox, the
// accounts at once, so a slow server holds up none of the others.
func (c *Coordinator) FetchOlder(ctx context.Context, scope Scope, atLeast int) OlderMail {
	ctx = model.BackgroundOf(ctx)
	targets := c.targets(ctx, scope)
	mores, fails := make([]bool, len(targets)), make([]bool, len(targets))
	var wg sync.WaitGroup
	for i, t := range targets {
		wg.Go(func() {
			m, err := t.syncer.Older(ctx, t.folder.ID, atLeast)
			if err != nil {
				c.recordFailure(ctx, t.account, err)
				fails[i] = true
				return
			}
			mores[i] = m
		})
	}
	wg.Wait()
	more, failed := slices.Contains(mores, true), slices.Contains(fails, true)
	switch {
	case more:
		return OlderMore
	case failed:
		return OlderFailed
	}
	return OlderNoneLeft
}

// FetchBody fetches and keeps a message's whole body; one newly fetched goes to the companion's
// intake (an invitation goes in the calendar once it is read).
func (c *Coordinator) FetchBody(ctx context.Context, message model.MessageID) error {
	return c.fetchBody(ctx, message, false)
}

// fetchBody is FetchBody, the intake run behind it when behind is set (an open's: the open never
// waits for the calendar's turn).
func (c *Coordinator) fetchBody(ctx context.Context, message model.MessageID, behind bool) error {
	row, err := c.cfg.Store.Message(ctx, message)
	if err != nil {
		return storeErr(err)
	}
	s, ok := c.current(ctx)[row.Account]
	if !ok {
		return ErrNoSuchMessage
	}
	k, err := s.TakeBody(ctx, message)
	if err != nil {
		return err
	}
	// Only a body this fetch kept goes to the intake (one fetched ahead meanwhile went there with
	// its pass).
	if behind {
		c.tookBodyBehind(ctx, s, message, k)
	} else {
		c.tookBody(ctx, s, message, k)
	}
	return nil
}

// TakeInvitation sees that a message an invitation lookup finds no record for is taken: an
// invitation held without its body is fetched (as FetchBody does, intake included), and one with
// its body goes to the intake again. A Graph message held from before its type marked it an
// invitation is fetched too: its body tells whether it is one. Any other message is left alone.
// At best: what cannot be had leaves the lookup to answer from what is held.
func (c *Coordinator) TakeInvitation(ctx context.Context, message model.MessageID) error {
	row, err := c.cfg.Store.Message(ctx, message)
	if err != nil {
		return storeErr(err)
	}
	s, ok := c.current(ctx)[row.Account]
	if !ok {
		return ErrNoSuchMessage
	}
	if !row.HasBody && (row.IsInvitation || s.Account().MailVia == model.MailViaGraph) {
		if err := c.FetchBody(ctx, message); err != nil {
			return err
		}
	} else if row.HasBody && row.IsInvitation && c.cfg.Companion != nil &&
		c.cfg.Companion.Fetched(ctx, s.Account(), []model.MessageID{message}) {
		c.calendarsBehind(ctx, s.Account())
	}
	return nil
}

// SearchServer is mail on the servers that matches q and is not held here, brought in as
// headers, up to limit: the servers are asked what of q they can be, in the accounts and folders
// it names, and what they answer that q does not match here is let go again. A q whose account
// or folder is none asks nothing (Find says so). The accounts are asked at the same time, each
// for SearchLimit at most: one that runs past it gives what it found by then and is named in
// TimedOut. Accounts that fail are named in Failed, their failure recorded. The accounts asked
// are those q's account: names (else all) that carry mail here, and of them, for a q with a
// folder:, those that hold one of its folders. Before any is asked, watch.Asking is told them;
// then each is told to watch.Done, one at a time, as it is done (answered in time or not, or
// failed), with what it brought in that q matches. Past limit, the accounts' finds are kept in the
// owner's order of the accounts, and the rest let go again.
func (c *Coordinator) SearchServer(ctx context.Context, q Query, limit int, watch SearchWatch) ServerSearch {
	ctx = model.BackgroundOf(ctx)
	search, err := c.search(ctx, q)
	if err != nil || limit <= 0 {
		return ServerSearch{}
	}
	asked := serverQuery(q, search)
	type answer struct {
		found    []model.MessageID
		timedOut bool
		failed   bool
	}
	var accounts []model.AccountID
	var syncers []mailSyncer
	for _, id := range c.order(ctx) {
		if len(search.Accounts) > 0 && !slices.Contains(search.Accounts, id) {
			continue
		}
		if !c.holdsAny(ctx, id, search.Folders) {
			continue
		}
		if s, ok := c.Syncer(id); ok {
			accounts, syncers = append(accounts, id), append(syncers, s)
		}
	}
	if watch.Asking != nil {
		watch.Asking(slices.Clone(accounts))
	}
	answers := make([]answer, len(accounts))
	var told sync.Mutex
	var wg sync.WaitGroup
	for i, id := range accounts {
		wg.Go(func() {
			within, cancel := c.searchBound(ctx)
			defer cancel()
			// A search asking the servers is work, not waiting: on the board as running, waiting
			// only while it waits for a connection.
			piece := c.cfg.Board.Start(id, activity.KindSearch, 0)
			more, err := syncers[i].SearchServer(withPiece(within, piece), asked, limit)
			late := err != nil && ctx.Err() == nil && errors.Is(within.Err(), context.DeadlineExceeded)
			endPiece(ctx, piece, err, len(more), 0)
			if err != nil && !late {
				c.recordFailure(ctx, id, err)
				answers[i] = answer{failed: true}
			} else {
				answers[i] = answer{found: c.keepMatching(ctx, search, more), timedOut: late}
			}
			if watch.Done != nil {
				told.Lock()
				defer told.Unlock()
				watch.Done(AccountFinds{Account: id, Found: answers[i].found, TimedOut: late, Failed: answers[i].failed})
			}
		})
	}
	wg.Wait()
	var out ServerSearch
	for i, a := range answers {
		out.Found = append(out.Found, a.found...)
		if a.timedOut {
			out.TimedOut = append(out.TimedOut, accounts[i])
		}
		if a.failed {
			out.Failed = append(out.Failed, accounts[i])
		}
	}
	if len(out.Found) > limit {
		past := out.Found[limit:]
		out.Found = out.Found[:limit:limit]
		gone, err := c.ForgetFound(ctx, past)
		if err != nil {
			// One that could not be let go stays among the finds, so the search's owner can.
			for _, id := range past {
				if !slices.Contains(gone, id) {
					out.Found = append(out.Found, id)
				}
			}
		}
	}
	return out
}

// holdsAny is whether the account holds one of folders, or folders is none. When its folders
// cannot be read it is taken to: asked, it answers for itself.
func (c *Coordinator) holdsAny(ctx context.Context, id model.AccountID, folders []model.FolderID) bool {
	if len(folders) == 0 {
		return true
	}
	held, err := c.cfg.Store.Folders(ctx, id)
	if err != nil {
		return true
	}
	return slices.ContainsFunc(held, func(f model.Folder) bool { return slices.Contains(folders, f.ID) })
}

// searchBound is ctx bounded by SearchLimit, for one account's part of a search on the servers
// (by the test's limit, when one is set).
func (c *Coordinator) searchBound(ctx context.Context) (context.Context, context.CancelFunc) {
	if c.cfg.SearchWithin != nil {
		return c.cfg.SearchWithin(ctx)
	}
	return context.WithTimeout(ctx, c.cfg.SearchLimit)
}

// SearchWatch is told how a search on the servers goes; a func left nil tells no one.
type SearchWatch struct {
	// Asking is told the accounts the search asks, once, before any is asked.
	Asking func([]model.AccountID)
	// Done is told each account asked as it is done, one at a time.
	Done func(AccountFinds)
}

// AccountFinds is what one account brought in, told as it is done with a search on the servers
// (nothing for one that failed).
type AccountFinds struct {
	Account model.AccountID
	// Found is the messages it brought in that the search matches.
	Found []model.MessageID
	// TimedOut is that it did not answer within the search's time limit; Found is what it
	// brought in before it.
	TimedOut bool
	// Failed is that its server could not be searched (not for the time limit).
	Failed bool
}

// ServerSearch is what a search on the servers brought in.
type ServerSearch struct {
	// Found is the messages brought in, in the owner's order of the accounts.
	Found []model.MessageID
	// TimedOut is the accounts that did not answer within the search's time limit; what they
	// brought in before it is in Found.
	TimedOut []model.AccountID
	// Failed is the accounts whose servers could not be searched, not for the time limit.
	Failed []model.AccountID
}

// serverQuery is q as the servers are asked it, search being q resolved: its words and subject,
// the people it names (People first, else from:, else to:), its days, read and flagged, and its folders.
// has: and is:focused have no question on a server; keepMatching sees to them.
func serverQuery(q Query, search store.MailSearch) ServerQuery {
	s := ServerQuery{Words: strings.Fields(q.Text), Subject: q.Subject, Unread: q.Unread, Flagged: q.Flagged,
		Folders: search.Folders, After: search.After, Before: search.Before}
	switch {
	case len(q.People) > 0:
		s.People, s.Direction = q.People, q.Direction
	case len(q.From) > 0:
		s.People, s.Direction = q.From, DirectionFrom
	case len(q.To) > 0:
		s.People, s.Direction = q.To, DirectionTo
	}
	return s
}

// keepMatching is the messages brought in that search matches here; the others are let go again
// (ForgetFound). One that could not be let go stays among them, so the search's owner can.
func (c *Coordinator) keepMatching(ctx context.Context, search store.MailSearch, found []model.MessageID) []model.MessageID {
	if len(found) == 0 {
		return nil
	}
	search.IDs = found
	rows, err := c.cfg.Store.FindMail(ctx, search, store.Cursor{}, len(found))
	if err != nil {
		return found
	}
	matched := map[model.MessageID]bool{}
	for _, r := range rows {
		matched[r.ID] = true
	}
	var kept, others []model.MessageID
	for _, id := range found {
		if matched[id] {
			kept = append(kept, id)
		} else {
			others = append(others, id)
		}
	}
	if len(others) == 0 {
		return kept
	}
	gone, err := c.ForgetFound(ctx, others)
	if err != nil {
		for _, id := range others {
			if !slices.Contains(gone, id) {
				kept = append(kept, id)
			}
		}
	}
	return kept
}

// ForgetFound lets go of the messages a server search brought in, once the search is done with
// (Syncer.ForgetFound, account by account). It answers those that went.
func (c *Coordinator) ForgetFound(ctx context.Context, ids []model.MessageID) ([]model.MessageID, error) {
	byAccount := map[model.AccountID][]model.MessageID{}
	for _, id := range ids {
		row, err := c.cfg.Store.Message(ctx, id)
		if err != nil {
			continue
		}
		byAccount[row.Account] = append(byAccount[row.Account], id)
	}
	var gone []model.MessageID
	for _, account := range c.order(ctx) {
		s, ok := c.Syncer(account)
		if !ok || len(byAccount[account]) == 0 {
			continue
		}
		went, err := s.ForgetFound(ctx, byAccount[account])
		gone = append(gone, went...)
		if err != nil {
			return gone, err
		}
	}
	return gone, nil
}

type target struct {
	account model.AccountID
	syncer  mailSyncer
	folder  model.Folder
}

// targets is what a scope covers, account by account in the owner's order.
func (c *Coordinator) targets(ctx context.Context, scope Scope) []target {
	var out []target
	for _, id := range c.order(ctx) {
		s, ok := c.Syncer(id)
		if !ok {
			continue
		}
		folders, err := c.cfg.Store.Folders(ctx, id)
		if err != nil {
			continue
		}
		for _, f := range folders {
			if (scope.all && f.Kind == model.FolderInbox) || (!scope.all && f.ID == scope.folder) {
				out = append(out, target{account: id, syncer: s, folder: f})
				break
			}
		}
	}
	return out
}

// order is the synced accounts in the owner's order, their syncers brought in step first.
func (c *Coordinator) order(ctx context.Context) []model.AccountID {
	current := c.current(ctx)
	list, err := c.cfg.Store.Accounts(ctx)
	if err != nil {
		return nil
	}
	var out []model.AccountID
	for _, a := range list {
		if _, ok := current[a.ID]; ok {
			out = append(out, a.ID)
		}
	}
	return out
}

// current brings the syncers in step with the store's accounts (see AccountsChanged) and
// answers them; when the store cannot answer, the syncers there are.
func (c *Coordinator) current(ctx context.Context) map[model.AccountID]mailSyncer {
	var list []model.Account
	var err error
	var stopped map[model.AccountID]bool
	c.mu.Lock()
	// A pass that read the accounts while another brought the syncers in step with newer ones reads
	// them again: applying what it read would put an account back as it was (the old mailbox's
	// syncer, or the old protocol's). Each pass of another is one more try, a few at most.
	exhausted := false
	for try := 0; ; try++ {
		seen := c.reconciled
		c.mu.Unlock()
		list, err = c.cfg.Store.Accounts(ctx)
		stopped = c.offHere(ctx)
		if hook := c.afterAccountsRead; hook != nil {
			hook(ctx)
		}
		c.mu.Lock()
		if err != nil || c.reconciled == seen {
			break
		}
		if try >= 8 {
			// Out of tries: what was read is old, so none of it is applied; the next pass applies the list.
			exhausted = true
			break
		}
	}
	var gone, moved []model.AccountID
	if err == nil && !exhausted {
		gone, moved = c.reconcile(list, stopped)
		c.reconciled++
	}
	out := make(map[model.AccountID]mailSyncer, len(c.entries))
	for id, e := range c.entries {
		out[id] = e.syncer
	}
	c.mu.Unlock()
	if c.cfg.Companion != nil {
		for _, id := range gone {
			c.cfg.Companion.Gone(id)
		}
	}
	if len(gone) > 0 && c.cfg.Events != nil {
		// Under tellMu: a state decided before the removal is told before the account goes.
		c.tellMu.Lock()
		for _, id := range gone {
			c.cfg.Events.Gone(id)
		}
		c.tellMu.Unlock()
	}
	c.tellMoved(ctx, moved)
	return out
}

// tellMoved tells of each account now signed in to another mailbox that its folders changed: what
// was held of the old one went with the change (store.ChangeAccount), and the lists shown are read
// again.
func (c *Coordinator) tellMoved(ctx context.Context, moved []model.AccountID) {
	if c.cfg.Events == nil {
		return
	}
	for _, id := range moved {
		folders, err := c.cfg.Store.Folders(ctx, id)
		if err != nil || len(folders) == 0 {
			continue
		}
		ids := make([]model.FolderID, 0, len(folders))
		for _, f := range folders {
			ids = append(ids, f.ID)
		}
		c.cfg.Events.Folders(id, nil, ids, nil)
	}
}

// offHere is the accounts turned off on this device: those not synced here. None when the store
// cannot say. Nothing waits in their queues (store.ErrUnsentWork, store.ErrAccountOff).
func (c *Coordinator) offHere(ctx context.Context) map[model.AccountID]bool {
	off, err := c.cfg.Store.OffAccounts(ctx)
	if err != nil {
		return nil
	}
	return off
}

// reconcile, with c.mu held; the accounts no longer synced, and those now signed in to another
// mailbox (model.SameMailbox). Those stopped (turned off on this device) are not synced.
func (c *Coordinator) reconcile(list []model.Account, stopped map[model.AccountID]bool) (gone, moved []model.AccountID) {
	carried := list[:0:0]
	for _, a := range list {
		if stopped[a.ID] {
			continue
		}
		if c.cfg.Accounts == nil || c.cfg.Accounts.Providers == nil || c.cfg.Accounts.Providers.Carries(a) {
			carried = append(carried, a)
		}
	}
	for id, e := range c.entries {
		if slices.ContainsFunc(carried, func(a model.Account) bool { return a.ID == id }) {
			continue
		}
		c.retire(e)
		gone = append(gone, id)
		c.opened.dropAccount(id)
		delete(c.entries, id)
		delete(c.lastErrors, id)
		delete(c.unreachable, id)
		delete(c.failedInRow, id)
		for _, area := range []string{AreaMail, AreaCalendar, AreaContacts} {
			delete(c.failLogged, logKey{account: id, area: area})
		}
		delete(c.told, id)
		delete(c.syncedAt, id)
		delete(c.settled, id)
		delete(c.turns, id)
		delete(c.looked, id)
		delete(c.kicks, id)
		delete(c.refused, id)
		delete(c.refusals, id)
		delete(c.probed, id)
		delete(c.remailed, id)
		delete(c.unfitPauses, id)
		delete(c.sendHolds, id)
		c.aheadBackoff.Answered(string(id))
		delete(c.aheadSignIn, id)
		c.release(id)
		delete(c.aheadNoted, id)
		// Its bodies went with it: what the bodies held come to is read again.
		c.bodyBytesDeleted = true
		delete(c.aheadPaused, id)
		if stop := c.aheadRestart[id]; stop != nil {
			stop()
		}
		delete(c.aheadRestart, id)
		delete(c.aheadTurns, aheadOwnServer(id))
	}
	for _, a := range carried {
		old, ok := c.entries[a.ID]
		if ok && sameConnection(old.account, a) {
			old.account = a
			old.syncer.Update(a)
			continue
		}
		if !ok {
			c.entries[a.ID] = &entry{account: a, syncer: c.newSyncer(a)}
			if c.looked[a.ID] == nil {
				c.looked[a.ID] = map[model.FolderID]uint32{}
			}
			continue
		}
		anew := !model.SameMailbox(old.account, a)
		c.renew(old, a, anew)
		if anew {
			moved = append(moved, a.ID)
		}
	}
	c.watchNew()
	return gone, moved
}

// renew gives the account a new syncer in place of old's, which is retired; with c.mu held. anew
// is for a mailbox held anew (another one, or this one reset): what was looked at of it is no
// news, so its mail is all fetched anew and never told as new mail, and its server is asked anew
// which protocol it offers, what it refused before counting for nothing.
func (c *Coordinator) renew(old *entry, a model.Account, anew bool) {
	e := &entry{account: a, syncer: c.newSyncer(a)}
	c.retire(old)
	// The old syncer's connections still out count in the new one's budget until they are let go.
	if next, isIMAP := e.syncer.(*Syncer); isIMAP {
		if prev, wasIMAP := old.syncer.(*Syncer); wasIMAP {
			next.succeed(prev)
		}
	}
	if anew {
		c.opened.dropAccount(a.ID)
		delete(c.looked, a.ID)
		delete(c.probed, a.ID)
		delete(c.refusals, a.ID)
		c.remailed[a.ID] = true
	}
	if c.looked[a.ID] == nil {
		// What a replaced syncer looked at stays looked at: the new one sees the same folders.
		c.looked[a.ID] = map[model.FolderID]uint32{}
	}
	c.entries[a.ID] = e
}

// newSyncer is a syncer of the account over its mail's protocol: Graph for an account whose mail
// comes over Graph, JMAP for one whose mail comes over JMAP (watched by its event source), else
// IMAP.
func (c *Coordinator) newSyncer(a model.Account) mailSyncer {
	id := a.ID
	cfg := Config{
		Account: a, Store: c.cfg.Store, Accounts: c.cfg.Accounts, Lock: c.cfg.Locks.For(a.ID), Budget: c.cfg.Budget,
		Now: c.cfg.Now, IdleTimeout: c.cfg.IdleTimeout, Journal: c.cfg.Journal,
		Changes: func(ch Change) { c.mailChanged(id, ch) }, Protections: c.cfg.Protections, Blocks: c.blocks, aheadClock: c.cfg.AheadClock,
		Reserved: c.cfg.Reserved, idleTimer: c.cfg.idleTimer, log: c.log, batch: c.cfg.batch, batchPiece: c.cfg.batchPiece, sendHold: c.sendHoldOf(id), waits: c.cfg.waits,
		Held: func(until time.Time) { c.wakeHeld(id, until) },
		FoldersChanged: func(added, changed, removed []model.FolderID) {
			if c.cfg.Events != nil {
				c.cfg.Events.Folders(id, added, changed, removed)
			}
		},
	}
	if c.cfg.shape != nil {
		c.cfg.shape(&cfg)
	}
	if a.MailVia == model.MailViaGraph {
		base := ""
		if c.cfg.GraphBase != nil {
			base = c.cfg.GraphBase(a)
		}
		return NewGraphSyncer(cfg, base)
	}
	if a.MailVia == model.MailViaJMAP {
		return NewJMAPSyncer(cfg)
	}
	return NewSyncer(cfg)
}

// sendHoldOf is the account's sending hold, made on first ask. With c.mu held.
func (c *Coordinator) sendHoldOf(id model.AccountID) *sendHold {
	h, ok := c.sendHolds[id]
	if !ok {
		h = &sendHold{}
		c.sendHolds[id] = h
	}
	return h
}

// retire stops an entry's watch and its syncer at once, without waiting for a server that
// stopped answering. With c.mu held.
func (c *Coordinator) retire(e *entry) {
	e.retirement = true
	if e.stopWatch != nil {
		e.stopWatch()
	}
	e.syncer.Retire()
}

func sameConnection(a, b model.Account) bool {
	return a.IMAP == b.IMAP && a.SMTP == b.SMTP && a.User == b.User && a.Email == b.Email && a.MailVia == b.MailVia
}

// watchNew starts a watch for every entry without one, once watching. With c.mu held.
func (c *Coordinator) watchNew() {
	if !c.watching || c.run == nil || c.run.Err() != nil {
		return
	}
	for id, e := range c.entries {
		if e.stopWatch != nil {
			continue
		}
		ctx, stop := context.WithCancel(c.run)
		e.stopWatch = stop
		s := e.syncer
		c.wg.Go(func() {
			defer stop()
			c.watch(ctx, id, s)
		})
	}
}

// watch watches the account's Inbox (IDLE) until ctx ends, syncing it first and again after
// each failure, waiting BackoffMin at first and twice as long each time up to BackoffMax.
func (c *Coordinator) watch(ctx context.Context, id model.AccountID, s mailSyncer) {
	delay := c.cfg.BackoffMin
	needsSync := true
	// Watching is on the board for as long as it runs; it shows only while it waits.
	piece := c.cfg.Board.Start(id, activity.KindWatch, 0)
	defer func() { piece.End(endReason(ctx, nil), 0, 0) }()
	for ctx.Err() == nil {
		if held, ok := c.heldFor(id); ok && !c.waitForOwner(ctx, piece, held) {
			// A watch started anew (a network change, a wake) for an account held asks nothing
			// either.
			return
		}
		// inTurn is whether a turn begun (begun) is still to be recorded.
		inTurn := false
		var begun turn
		err := func() error {
			if needsSync {
				begun = c.begin(ctx, id)
				inTurn = true
			}
			inbox, err := s.Inbox(ctx)
			if err != nil {
				return err
			}
			if needsSync {
				if err := c.syncFolder(ctx, id, s, inbox); err != nil {
					return err
				}
				needsSync = false
				// The server answered: an earlier failure is over now, not when the IDLE ends.
				c.end(ctx, begun, nil)
				inTurn = false
				c.journalSync(ctx, id, nil)
			}
			changed, told, err := c.idleOn(ctx, id, s, inbox.ID)
			if err != nil {
				return err
			}
			for _, f := range told {
				begun = c.begin(ctx, id)
				inTurn = true
				if err := c.syncFolder(ctx, id, s, f); err != nil {
					if sw, ok := s.(setWatcher); ok {
						sw.Untold(f.ID)
					}
					return err
				}
				c.end(ctx, begun, nil)
				inTurn = false
			}
			if changed {
				begun = c.begin(ctx, id)
				inTurn = true
				err := c.syncFolder(ctx, id, s, inbox)
				if err == nil {
					c.end(ctx, begun, nil)
					inTurn = false
				}
				return err
			}
			// The IDLE ran its time: what was queued meanwhile goes before the next one.
			if n, err := c.cfg.Store.PendingCount(ctx, id); err == nil && n == 0 {
				return nil
			}
			begun = c.begin(ctx, id)
			inTurn = true
			if err := c.sendActions(ctx, id, s); err != nil {
				return err
			}
			c.end(ctx, begun, nil)
			inTurn = false
			return nil
		}()
		if ctx.Err() != nil {
			if inTurn {
				// Ends the turn, telling nothing.
				c.end(ctx, begun, err)
			}
			return
		}
		if err == nil {
			delay = c.cfg.BackoffMin
			continue
		}
		var held *mailHold
		if inTurn {
			held = c.end(ctx, begun, err)
		} else {
			held = c.recordFailure(ctx, id, err)
		}
		c.journalSync(ctx, id, err)
		needsSync = true
		if held != nil {
			// Refused, or the owner's to settle: nothing is asked again until the owner acts or a
			// sync goes through.
			if !c.waitForOwner(ctx, piece, held) {
				return
			}
			delay = c.cfg.BackoffMin
			continue
		}
		piece.Wait(waitFor(err))
		if !c.backOff(ctx, delay) {
			return
		}
		piece.Resume()
		delay = min(delay*2, c.cfg.BackoffMax)
	}
}

// mailHold is an account's mail waiting for the owner: lifted is closed once the hold is lifted,
// and wait is what the watch shows it waits on.
type mailHold struct {
	lifted chan struct{}
	wait   activity.Wait
}

// holdOf is what the account's mail waits on after se, and whether se holds it at all: the mail's
// own failure (a calendar's or the contacts' leaves the mail alone) that asks the owner to sign in
// (activity.WaitSignIn), or that only the owner can settle (activity.WaitOwner): mail its
// organization blocks, a server that cannot be reached safely, and a BAD to the IMAP sign-in.
// Anything else (a server name
// that does not exist among them, which a device with no network is told too) is tried again on
// its own.
func holdOf(se *SyncError) (activity.Wait, bool) {
	if cmp.Or(se.Area, AreaMail) != AreaMail {
		return "", false
	}
	if stateOf(se) == StateSignInNeeded {
		return activity.WaitSignIn, true
	}
	if se.Kind == KindGraph && se.Detail == DetailMailBlocked || unsafeConnection(se) || badSignIn(se) {
		return activity.WaitOwner, true
	}
	return "", false
}

// unsafeConnection is a server the mail comes from that cannot be reached safely (no STARTTLS
// offered, a certificate that does not verify, data sent before TLS): the account's setup, or
// someone in the middle, which trying again does not mend. Over HTTP (JMAP, Graph, the sign-in
// server) it is a certificate. The submission server's is the sending's alone (sendHold).
func unsafeConnection(se *SyncError) bool {
	var ie *imap.Error
	var ge *graph.Error
	switch {
	case se.Kind == KindSignInServer:
		return errors.Is(se.Err, oauth.ErrCertificate)
	case se.Kind == KindJMAP:
		return errors.Is(se.Err, jmap.ErrCertificate)
	case se.Kind == KindGraph && errors.As(se.Err, &ge):
		return ge.Kind == graph.KindCertificate
	case se.Kind == KindIMAP && errors.As(se.Err, &ie):
		switch ie.Kind {
		case imap.KindStartTLSNotOffered, imap.KindCertificate, imap.KindDataBeforeTLS:
			return true
		}
	}
	return false
}

// badSignIn is a BAD to the IMAP sign-in (LOGIN or AUTHENTICATE): the owner's to settle, as a
// server that will not take the sign-in as it is made, never the credential sent again on a timer.
func badSignIn(se *SyncError) bool {
	var ie *imap.Error
	return se.Kind == KindIMAP && errors.As(se.Err, &ie) && ie.Kind == imap.KindBad && imap.SignInCommand(ie.Command)
}

// liftSendHold lets the account's held sending go again (the owner acted).
func (c *Coordinator) liftSendHold(id model.AccountID) {
	c.mu.Lock()
	h := c.sendHolds[id]
	c.mu.Unlock()
	h.lift()
}

// heldFor is the account's hold, while its mail waits for the owner; false for an account not
// held.
func (c *Coordinator) heldFor(id model.AccountID) (*mailHold, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	held, ok := c.holds[id]
	return held, ok
}

// waitForOwner waits, shown on piece, until the account's hold is lifted; false when ctx ended
// first.
func (c *Coordinator) waitForOwner(ctx context.Context, piece *activity.Piece, held *mailHold) bool {
	select {
	case <-held.lifted:
		return true
	default:
	}
	piece.Wait(held.wait)
	select {
	case <-ctx.Done():
		return false
	case <-held.lifted:
		piece.Resume()
		return true
	}
}

// release lifts the account's hold, if it has one, and counts the act that lifted it (acted). With
// c.mu held.
func (c *Coordinator) release(id model.AccountID) {
	if held, ok := c.holds[id]; ok {
		c.acted[id]++
		close(held.lifted)
		delete(c.holds, id)
	}
}

// backOff waits delay before a failed watch tries again (the test's wait, when one is set); false
// when ctx ended first.
func (c *Coordinator) backOff(ctx context.Context, delay time.Duration) bool {
	if c.backoff != nil {
		select {
		case <-ctx.Done():
			return false
		case <-c.backoff(delay):
			return true
		}
	}
	t := time.NewTimer(delay)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// idleOn waits on the account's Inbox; where the syncer can watch the watch set's other folders
// beside it (NOTIFY), they are watched too, and those with new mail are told.
func (c *Coordinator) idleOn(ctx context.Context, id model.AccountID, s mailSyncer, inbox model.FolderID) (bool, []model.Folder, error) {
	sw, ok := s.(setWatcher)
	if !ok {
		changed, err := s.Idle(ctx, inbox)
		return changed, nil, err
	}
	var others []model.FolderID
	if alerts, err := c.cfg.Store.AlertFolders(ctx, id); err == nil {
		for _, f := range alerts {
			if f != inbox {
				others = append(others, f)
			}
		}
	}
	w, err := sw.IdleWith(ctx, inbox, others)
	if err != nil {
		return false, nil, err
	}
	var told []model.Folder
	for _, fid := range w.others {
		if f, err := c.cfg.Store.Folder(ctx, fid); err == nil {
			told = append(told, f)
		}
	}
	return w.changed, told, nil
}

// poll refreshes everything at once, then every PollInterval, and again soon after the accounts
// changed, until ctx ends.
func (c *Coordinator) poll(ctx context.Context) {
	// The first refresh is at once.
	now := make(chan time.Time, 1)
	now <- time.Time{}
	var next <-chan time.Time = now
	for first := true; ; first = false {
		select {
		case <-ctx.Done():
			return
		case <-next:
		case <-c.poke:
		}
		if !first {
			// A server whose probe told nothing (out of reach at the start) is asked again at each
			// poll after the start's, never faster than the poll goes.
			c.decideProtocols(nil)
		}
		c.refreshAll(ctx, true)
		next = c.after(PacePoll, c.cfg.PollInterval)
	}
}

// pokePoll asks the poller for a refresh soon (an account was added); one asked for already does.
func (c *Coordinator) pokePoll() {
	select {
	case c.poke <- struct{}{}:
	default:
	}
}

// mailChanged tells a change to a folder's mail, with the folder's unread count. Mail a sync
// brings to a folder not yet synced in this process (or since the server renumbered it) was there
// to be seen, and is not told as added.
func (c *Coordinator) mailChanged(id model.AccountID, ch Change) {
	c.countNew(id, ch)
	if len(ch.Removed) > 0 {
		// Bodies may have gone with the rows: what the bodies held come to is read again.
		c.mu.Lock()
		c.bodyBytesDeleted = true
		c.mu.Unlock()
	}
	if c.cfg.Events == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), storeTime)
	defer cancel()
	if ch.Synced && len(ch.Added) > 0 {
		f, err := c.cfg.Store.Folder(ctx, ch.Folder)
		c.mu.Lock()
		under, ok := c.looked[id][ch.Folder]
		c.mu.Unlock()
		if err != nil || !ok || under != f.UIDValidity {
			ch.Added = nil
		}
	}
	if ch.empty() {
		return
	}
	c.mu.Lock()
	_, known := c.entries[id]
	c.mu.Unlock()
	if !known {
		return
	}
	unread, err := c.cfg.Store.UnreadCountIn(ctx, ch.Folder)
	if err != nil {
		return
	}
	// The threads of what is held now (a message moved away is still held), beside those of what
	// went for good, which the step that removed it named before it did.
	here, err := c.cfg.Store.ThreadsOf(ctx, slices.Concat(ch.Added, ch.Changed, ch.Removed))
	if err != nil {
		return
	}
	threads := slices.Concat(ch.Threads, here)
	slices.Sort(threads)
	if ch.Ahead && len(ch.Added) == 0 && len(ch.Removed) == 0 {
		c.cfg.Events.MailAhead(id, ch.Folder, ch.Changed, slices.Compact(threads), unread)
		return
	}
	c.cfg.Events.Mail(id, ch.Folder, ch.Added, ch.Changed, ch.Removed, slices.Compact(threads), unread)
}

// begin tells that a turn talking to the account's server has started; record ends it. The turn
// counts until then even when ctx ended, so every begin has its record.
func (c *Coordinator) begin(ctx context.Context, id model.AccountID) turn {
	c.mu.Lock()
	c.turns[id]++
	if c.turns[id] == 1 {
		c.begunAt[id] = c.cfg.Now()
	}
	t := turn{account: id, acted: c.acted[id]}
	c.mu.Unlock()
	if ctx.Err() == nil {
		c.tell(ctx, id, StateSyncing)
	}
	return t
}

// turn is a turn begun (begin): its account, and the owner's acts counted as it began (acted).
type turn struct {
	account model.AccountID
	acted   uint64
}

// end records how the turn t went, as record does; a refusal ending a turn begun before the owner
// acted, or before a sync lifted the account's hold, was tried with what has since been put right:
// it holds nothing, says nothing and leaves the account in the state it settled in.
func (c *Coordinator) end(ctx context.Context, t turn, err error) *mailHold {
	return c.recordTurn(ctx, t.account, err, &t.acted)
}

// tell tells the account's state ("" keeps the one told) and its pending count, when either
// changed since last told.
func (c *Coordinator) tell(ctx context.Context, id model.AccountID, state string) {
	c.tellMu.Lock()
	defer c.tellMu.Unlock()
	c.tellLocked(ctx, id, state)
}

// tellLocked is tell with c.tellMu held.
func (c *Coordinator) tellLocked(ctx context.Context, id model.AccountID, state string) {
	pending, perr := c.cfg.Store.PendingCount(context.WithoutCancel(ctx), id)
	c.mu.Lock()
	if _, ok := c.entries[id]; !ok {
		// Removed meanwhile, or never synced here.
		c.mu.Unlock()
		return
	}
	last := c.told[id]
	if perr != nil {
		pending = last.pending
	}
	if state == "" {
		state = last.state
	}
	if state == "" {
		// Nothing told yet: the first turn tells.
		c.mu.Unlock()
		return
	}
	if state == StateSynced && c.comingBack[id] {
		// Another part went through while one is still to be synced again.
		state = StateSyncing
	}
	if state != StateSyncing {
		c.settled[id] = state
		if c.turns[id] > 0 {
			// Another turn still runs: its end tells how the account is left.
			state = StateSyncing
		}
	}
	now := told{state: state, pending: pending, synced: c.syncedAt[id]}
	if now == last {
		c.mu.Unlock()
		return
	}
	c.told[id] = now
	c.mu.Unlock()
	if c.cfg.Events != nil {
		c.cfg.Events.Sync(id, state, pending, now.synced)
	}
}

// record ends a turn begin started, keeps what the account last failed with, nil when it
// succeeded, and tells the state it leaves the account in (syncing while another turn runs). A
// failure met outside a turn is recordFailure's. A first failure to reach the servers in a row is passed over (the retry
// decides): the state settled before it is told again. From the second on it is kept, and the
// account is offline. A ctx that ended, or a turn that was cancelled, tells nothing.
//
// It returns the account's hold when err holds its mail (holdOf): its lifted channel is closed
// once the hold is lifted, already closed when it was lifted meanwhile; nil otherwise.
func (c *Coordinator) record(ctx context.Context, id model.AccountID, err error) *mailHold {
	return c.recordTurn(ctx, id, err, nil)
}

// recordTurn is record, and end when acted is the turn's count of the owner's acts.
func (c *Coordinator) recordTurn(ctx context.Context, id model.AccountID, err error, acted *uint64) *mailHold {
	c.mu.Lock()
	// A turn that never began (no begin) has no duration: 0 logs none.
	var took time.Duration
	if begun, ok := c.begunAt[id]; ok {
		took = c.cfg.Now().Sub(begun)
	}
	// The owner acted, or a sync lifted the hold, since the turn began: a refusal now was met by an
	// attempt with what has been put right since.
	stale := acted != nil && *acted != c.acted[id]
	if c.turns[id] > 1 {
		c.turns[id]--
	} else {
		delete(c.turns, id)
		delete(c.begunAt, id)
	}
	c.mu.Unlock()
	if err != nil && ctx.Err() == nil {
		c.logFailure(id, asSync(err), took)
	}
	if err != nil && stale && ctx.Err() == nil {
		if _, holds := holdOf(asSync(err)); holds {
			// Forgotten: the account is left in the state it settled in, as when a server asks
			// to wait.
			c.mu.Lock()
			state := cmp.Or(c.settled[id], StateSynced)
			c.mu.Unlock()
			c.tell(ctx, id, state)
			return nil
		}
	}
	held := c.outcome(ctx, id, err)
	c.noteRefusal(ctx, id, err)
	return held
}

// recordFailure keeps a failure met outside a turn (a search, older mail, a watch's IDLE) as
// record does, and tells the state it leaves the account in.
func (c *Coordinator) recordFailure(ctx context.Context, id model.AccountID, err error) *mailHold {
	if err != nil && ctx.Err() == nil {
		c.logFailure(id, asSync(err), 0)
	}
	return c.outcome(ctx, id, err)
}

// outcome is record's work past ending the turn, and returns what record does.
func (c *Coordinator) outcome(ctx context.Context, id model.AccountID, err error) *mailHold {
	if ctx.Err() != nil {
		return nil
	}
	var se *SyncError
	if err != nil {
		se = asSync(err)
		if se.Kind == KindCancelled {
			return nil
		}
	}
	// A success leaves a calendar's or the contacts' failure recorded while their part still fails:
	// a sync of the mail alone says nothing of them.
	partFailing := ""
	if se == nil && c.cfg.Companion != nil {
		partFailing, _ = c.cfg.Companion.Failing(id)
	}
	c.tellMu.Lock()
	defer c.tellMu.Unlock()
	c.mu.Lock()
	if _, ok := c.entries[id]; !ok {
		// Removed meanwhile, or never synced here.
		c.mu.Unlock()
		return nil
	}
	var state string
	var held *mailHold
	signedIn := false
	switch {
	case se == nil:
		delete(c.failedInRow, id)
		signedIn = c.aheadSignIn[id]
		delete(c.aheadSignIn, id)
		c.release(id)
		c.syncedAt[id] = c.cfg.Now()
		if last := c.lastErrors[id]; last == nil || cmp.Or(last.Area, AreaMail) != partFailing {
			delete(c.lastErrors, id)
		}
		delete(c.unreachable, id)
		state = StateSynced
	case unreachable(se):
		c.unreachable[id]++
		if c.unreachable[id] < 2 {
			state = cmp.Or(c.settled[id], StateOffline)
			c.mu.Unlock()
			c.tellLocked(ctx, id, state)
			return nil
		}
		c.lastErrors[id] = se
		state = StateOffline
	case asksToWait(se):
		// The server answered, and asked to come back later past the client's own tries: no
		// error, and no sync through either. It is synced again on the backoff (comeBack), the
		// account syncing until then; with no run to do so, it stays in the state it was in.
		state = cmp.Or(c.settled[id], StateSynced)
		if c.comeBackFor(id) {
			state = StateSyncing
		}
		c.mu.Unlock()
		c.tellLocked(ctx, id, state)
		return nil
	default:
		delete(c.unreachable, id)
		c.lastErrors[id] = se
		state = stateOf(se)
		if wait, ok := holdOf(se); ok {
			if held, ok = c.holds[id]; !ok {
				held = &mailHold{lifted: make(chan struct{}), wait: wait}
				c.holds[id] = held
			}
		}
	}
	c.mu.Unlock()
	if signedIn {
		// Fetching ahead held for a refused sign-in goes on now that the account signs in.
		c.prefetchSoon(id)
	}
	c.tellLocked(ctx, id, state)
	return held
}

// comeBackFor has the account synced again on the backoff, unless that is under way already, and
// answers whether it will be; false with no run to do it in. With c.mu held.
func (c *Coordinator) comeBackFor(id model.AccountID) bool {
	run := c.run
	if c.paused || run == nil || run.Err() != nil {
		return false
	}
	if !c.comingBack[id] {
		c.comingBack[id] = true
		// Under c.mu: never to a WaitGroup already waited out.
		c.wg.Go(func() { c.comeBack(run, id) })
	}
	return true
}

// comeBack syncs the account again (its queue, folders, calendars and contacts) after BackoffMin,
// then twice as long each time up to BackoffMax, for as long as its server still asks to wait.
func (c *Coordinator) comeBack(run context.Context, id model.AccountID) {
	done := func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		delete(c.comingBack, id)
	}
	for delay := c.cfg.BackoffMin; c.backOff(run, delay); delay = min(delay*2, c.cfg.BackoffMax) {
		s, ok := c.Syncer(id)
		if _, held := c.heldFor(id); !ok || held {
			break
		}
		ctx := retry.Paced(model.BackgroundOf(run))
		t := c.begin(ctx, id)
		var err error
		if n, cerr := c.cfg.Store.PendingCount(ctx, id); cerr != nil || n > 0 {
			err = c.sendActions(ctx, id, s)
		}
		if err == nil {
			err = c.refresh(ctx, id, s)
		}
		c.journalSync(ctx, id, err)
		if comp := c.cfg.Companion; comp != nil && ctx.Err() == nil {
			derr := comp.Refresh(ctx, s.Account())
			if err == nil {
				err = derr
			} else if derr != nil {
				c.logFailure(id, asSync(derr), 0)
			}
		}
		again := err != nil && asksToWait(asSync(err))
		if !again {
			done()
		}
		c.end(ctx, t, err)
		if !again {
			if err == nil {
				accountDone(ctx, id, nil)
				c.afterRefresh(ctx, id)
			}
			return
		}
	}
	done()
}

// logKey is an account's part, whose failures are logged once while they stay alike.
type logKey struct {
	account model.AccountID
	area    string
}

// logFailure logs the account's failure se, met took after its turn began (0: outside a turn),
// with its protocol, command and code, how long it took and how many failures in a row it makes:
// once while the part keeps failing alike, again when its code changes or after journalRepeat. A
// failure that only asks to wait, or reaches no server for the first time, is logged at Info,
// others at Warn. A sync cut short is not logged.
func (c *Coordinator) logFailure(id model.AccountID, se *SyncError, took time.Duration) {
	if se == nil || se.Kind == KindCancelled {
		return
	}
	code, now := se.Code(), c.cfg.Now()
	key := logKey{account: id, area: cmp.Or(se.Area, AreaMail)}
	c.mu.Lock()
	c.failedInRow[id]++
	attempt := c.failedInRow[id]
	last, ok := c.failLogged[key]
	if ok && last.code == code && now.Sub(last.at) < journalRepeat {
		c.mu.Unlock()
		return
	}
	c.failLogged[key] = note{code: code, at: now}
	firstUnreachable := unreachable(se) && c.unreachable[id] == 0
	c.mu.Unlock()
	attrs := append([]any{"account", string(id)}, se.logged()...)
	if took > 0 {
		attrs = append(attrs, "ms", took.Milliseconds())
	}
	attrs = append(attrs, "attempt", attempt)
	if firstUnreachable || asksToWait(se) {
		c.log.Info("sync failed", attrs...)
		return
	}
	c.log.Warn("sync failed", attrs...)
}

// stateOf is the state a failure other than an unreachable server, or one asking to wait, leaves
// the account in: sign-in needed where the failure's class says so (the hold for a refused
// sign-in reads it too). A send refused for good and a change given up are the message's, not the
// account's: its server answered, and they are in the journal.
func stateOf(se *SyncError) string {
	if failure.Of(se) == model.FailureSignIn {
		return StateSignInNeeded
	}
	switch se.Kind {
	case KindActionAbandoned:
		return StateSynced
	case KindGraph:
		if graphSendRefusals[se.Detail] {
			return StateSynced
		}
	case KindSMTP:
		if _, refused := sendRefusal(se.Err); refused {
			return StateSynced
		}
	}
	return StateError
}

// unreachable is a failure to reach the account's servers: the network, or a server name that
// does not exist, which a device with no network is told too (Darwin's resolver answers no such
// host offline). Either keeps its own code.
func unreachable(e *SyncError) bool {
	switch e.Kind {
	case KindIMAP:
		var ie *imap.Error
		return errors.Is(e.Err, imap.ErrNet) || errors.As(e.Err, &ie) && ie.Kind == imap.KindUnknownHost
	case KindSMTP:
		var se *smtp.Error
		return errors.As(e.Err, &se) && (se.Kind == smtp.KindNet || se.Kind == smtp.KindUnknownHost)
	case KindDAV:
		return errors.Is(e.Err, dav.ErrNet) || errors.Is(e.Err, dav.ErrUnknownHost)
	case KindGraph:
		return errors.Is(e.Err, graph.ErrNet) || errors.Is(e.Err, graph.ErrUnknownHost)
	case KindJMAP:
		return errors.Is(e.Err, jmap.ErrTransport) || errors.Is(e.Err, jmap.ErrTimeout) || errors.Is(e.Err, jmap.ErrUnknownHost)
	case KindSignInServer:
		return errors.Is(e.Err, oauth.ErrUnknownHost)
	}
	return false
}

// journalSync notes the account's mail sync by its code ("" when it worked). Every failure is
// noted, the first unreachable one and a repeat too: the journal keeps one entry for failures
// alike and counts the repeats in it, so a watch that keeps failing does not push everything else
// out. A ctx that ended notes nothing.
func (c *Coordinator) journalSync(ctx context.Context, id model.AccountID, err error) {
	if c.cfg.SyncJournal == nil || ctx.Err() != nil {
		return
	}
	code, class := "", model.FailureNone
	if err != nil {
		se := asSync(err)
		if se.Kind == KindCancelled {
			return
		}
		code, class = se.Code(), failure.Of(se)
	}
	c.cfg.SyncJournal.NoteSync(id, "mail", code, class)
}

// ResetAccount drops what is held of the account's mail, calendars and contacts
// (store.ResetAccountTelling) and has all of it synced again from the server, as a mailbox held
// anew: none of it told as new mail, its server asked again which protocol it offers. It waits for
// the account's turn, shared by its mail, calendars and contacts, and holds it until its syncers
// are new: nothing an old one fetched lands after the drop. A change under way outside the turn
// (a send claimed) is left to it. told hears how far the deletion of its messages has got.
func (c *Coordinator) ResetAccount(ctx context.Context, id model.AccountID, told func(done, total int)) error {
	lock := c.cfg.Locks.For(id)
	if err := lock.AcquireFirst(ctx); err != nil {
		return err
	}
	held := true
	release := func() {
		if held {
			held = false
			lock.Release()
		}
	}
	defer release()
	dropped := c.cfg.Store.ResetAccountTelling(ctx, id, lock.Claimed, told)
	// Stopped partway or not, its sync state is gone: the account is synced anew either way, and
	// its folders told changed.
	c.mu.Lock()
	if old, ok := c.entries[id]; ok {
		c.renew(old, old.account, true)
		c.watchNew()
	}
	// Its bodies went: what the bodies held come to is read again. Today's fetching ahead starts
	// again, as the store's figure does.
	c.bodyBytesDeleted = true
	delete(c.aheadSpent, id)
	delete(c.aheadPaused, id)
	c.mu.Unlock()
	if c.cfg.Companion != nil {
		c.cfg.Companion.Gone(id)
	}
	release()
	after := context.WithoutCancel(ctx)
	c.tellMoved(after, []model.AccountID{id})
	changed := c.AccountsChanged(after)
	if dropped != nil {
		return storeErr(dropped)
	}
	return changed
}
