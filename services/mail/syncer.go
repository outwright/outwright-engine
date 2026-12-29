// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/outwright/outwright-engine/adapters/imap"
	"github.com/outwright/outwright-engine/adapters/retry"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/accounts"
	"github.com/outwright/outwright-engine/store"
)

const (
	// IdleTimeout is how long one IDLE waits: short, so a connection a network dropped without a
	// word is found within minutes.
	IdleTimeout = 9 * time.Minute
	// batch is how many summaries one turn fetches.
	batch = 200
	// batchPiece is how much of a batch is fetched before the owner's changes waiting for the
	// account's turn are let go first.
	batchPiece = 50
	// maxFolders is the most folders an account's list holds.
	maxFolders = 1_000
	// maxPending is the most queued changes one run takes.
	maxPending = 10_000
	// logoutWait is how long a LOGOUT is given before the connection is closed (a server that
	// stopped answering).
	logoutWait = 2 * time.Second
)

// batchRows is how many summaries one turn of a sync fetches.
func (s *Syncer) batchRows() int {
	if s.batchSize > 0 {
		return s.batchSize
	}
	return batch
}

// batchPieceRows is how many of a batch are fetched before the owner's waiting changes go.
func (s *Syncer) batchPieceRows() int {
	if s.pieceSize > 0 {
		return s.pieceSize
	}
	return batchPiece
}

// syncWindow is how far back the account's folders are kept in step: its sync window
// (store.SettingSyncWindowDays, the account's own, L184), 90 days unless set; the default when the
// store cannot say.
func syncWindow(ctx context.Context, st *store.Store, account model.AccountID) time.Duration {
	return days(syncWindowDays(ctx, st, account))
}

// syncWindowDays is the account's sync window in days.
func syncWindowDays(ctx context.Context, st *store.Store, account model.AccountID) int {
	n, err := st.SyncWindowDays(ctx, account)
	if err != nil {
		return store.DefaultSyncWindowDays
	}
	return n
}

func days(n int) time.Duration { return time.Duration(n) * 24 * time.Hour }

// Journal is where each send's outcome is noted, by code ("" for a message the server took) and
// its failure's class (FailureRefused for one refused for good, back in Drafts), and each queued
// change given up and undone (NoteSync of AreaMail, by its code and class): the message's, never
// a failure of the account's sync.
type Journal interface {
	NoteSend(account model.AccountID, code string, class model.FailureClass)
	NoteSync(account model.AccountID, kind, code string, class model.FailureClass)
}

// Config is what a Syncer works with.
type Config struct {
	// Budget is how many connections the account may have open; zero is DaemonBudget.
	Budget   Budget
	Account  model.Account
	Store    *store.Store
	Accounts *accounts.Service
	// Lock is the account's turn, shared by every syncer the account has had; nil gives the
	// syncer one of its own.
	Lock *accounts.Lock
	// Now is the clock; nil is time.Now.
	Now func() time.Time
	// IdleTimeout is one IDLE's longest wait; zero is IdleTimeout.
	IdleTimeout time.Duration
	// Journal notes each send; nil notes nowhere.
	Journal Journal
	// Changes is told what each step did to a folder's mail in the store; nil tells no one.
	Changes func(Change)
	// FoldersChanged is told what a folder sync changed in the account's folders; nil tells no one.
	FoldersChanged func(added, changed, removed []model.FolderID)
	// Protections are the build's, asked when a body is kept and a draft is saved or sent; nil
	// is none.
	Protections *Protections
	// Blocks is told each sync's new mail, to move a blocked sender's to Junk; nil moves none.
	Blocks *Blocks
	// Reserved are the names of folders at the top of the mailbox never listed (CoordinatorConfig's).
	Reserved []string
	// batch and batchPiece, when set (by tests), are how many summaries one turn fetches and how
	// many go before the owner's waiting changes are let through; zero is batch and batchPiece.
	batch, batchPiece int
	// indexPage, when set (by tests), is how many held messages a reconcile compares with the
	// server at a time; zero is the IMAP adapter's page.
	indexPage int
	// jmapWindow, when set (by tests), is the most messages a JMAP folder's window is asked for and
	// a round of messages matched to their Emails holds; zero is maxJMAPWindow.
	jmapWindow int
	// beforeRows, when set (by tests), runs in a JMAP syncer between numbering the rows it fetched
	// and writing them, with the account it syncs.
	beforeRows func(model.Account)
	// jmapWatchRetry and jmapWatchRetryMax, when set (by tests), are the first wait before a JMAP
	// event source is opened again and the longest; zero is the usual second and five minutes.
	jmapWatchRetry, jmapWatchRetryMax time.Duration
	// renumberPage and maxRenumberPages, when set (by tests), are how many messages a page of a
	// folder's renumbering holds and how many pages a folder may take; zero is the usual.
	renumberPage, maxRenumberPages int
	// reportTries, when set (by tests), is how many counted tries a report Graph keeps failing for
	// a passing reason holds its move back; zero is reportTries' day of them.
	reportTries int
	// graphPages, when set (by tests), is how many pages of one listing the Graph client follows;
	// zero is the adapter's maxPages.
	graphPages int
	// outsideWindow, when set (by tests), is how many held messages dated before the window one
	// Graph sync of a folder refreshes by id; zero is maxOutsideWindow.
	outsideWindow int
	// aheadClock times fetching ahead's sets on the network and its groups of writes; nil is
	// time.Now (a test's clock, CoordinatorConfig.AheadClock).
	aheadClock func() time.Time
	// idleTimer starts an IMAP IDLE's timers (imap.Client.TimeIdlesWith); nil is time.AfterFunc
	// (a test's hand-fired timers, CoordinatorConfig.idleTimer).
	idleTimer func(d time.Duration, f func()) (stop func() bool)
	// Held is told the release time of each held send a run of the queue left waiting (Undo
	// send), so the queue runs again then; nil tells nobody.
	Held func(until time.Time)
	// smtpWaits are the SMTP servers' pauses (a 421 or 451 waited out); nil is retry.Shared (a
	// test's own, on its clock).
	smtpWaits *retry.Waits
	// waits are the IMAP servers' pauses; nil is retry.Shared (a test's own, on its clock).
	waits *retry.Waits
	// sendHold is the account's sending held for the owner, kept across its syncers (the
	// coordinator's); nil is the syncer's own.
	sendHold *sendHold
	// log is where what the syncer does on its own (the JMAP event source) is logged; nil logs
	// nowhere.
	log *slog.Logger
}

// Change is what one step did to a folder's mail in the store.
type Change struct {
	Folder                  model.FolderID
	Added, Changed, Removed []model.MessageID
	// Synced: the added mail came with a sync of the folder (not a look for older mail, a search
	// or the owner's own change).
	Synced bool
	// Threads are the threads of Removed, each named by its first message, as they stood before
	// the messages went (the threads of the others are looked up when told).
	Threads []model.MessageID
	// Ahead: the change came from fetching ahead (a row's facts learnt from its body), which the
	// clients are told joined with others of its folder (Events.MailAhead).
	Ahead bool
}

// aheadTell is tell with every change marked as fetching ahead's.
func aheadTell(tell func(Change)) func(Change) {
	return func(c Change) {
		c.Ahead = true
		tell(c)
	}
}

func (c Change) empty() bool { return len(c.Added)+len(c.Changed)+len(c.Removed) == 0 }

// Syncer keeps one account's store in step with its IMAP server: folders, the sync window's
// headers in each folder, bodies on request, and the owner's queued changes.
//
// Every connection is lent by the account's Broker, the owner's work first: the owner's opens run
// beside the background work, never behind it. What must not run twice at once (the queue, folder
// edits, and syncs, which send the queue first) takes the account's turn (its Lock) as well.
type Syncer struct {
	store    *store.Store
	accounts *accounts.Service
	lock     *accounts.Lock
	now      func() time.Time
	// aheadNow times fetching ahead (Config.aheadClock).
	aheadNow func() time.Time
	// batchSize and pieceSize are Config's batch and batchPiece.
	batchSize, pieceSize int
	// indexPageSize is Config's indexPage.
	indexPageSize int
	// renumberSize and renumberPages are Config's renumberPage and maxRenumberPages.
	renumberSize, renumberPages int
	idleTimeout                 time.Duration
	// idleTimer starts the IDLE's timers on each connection (Config.idleTimer); nil is time.AfterFunc.
	idleTimer   func(d time.Duration, f func()) (stop func() bool)
	journal     Journal
	changes     func(Change)
	held        func(time.Time)
	folders     func(added, changed, removed []model.FolderID)
	protections *Protections
	// smtpWaits are the SMTP servers' pauses (Config.smtpWaits).
	smtpWaits *retry.Waits
	// waits are the IMAP servers' pauses (Config.waits).
	waits *retry.Waits
	// sendHold is the account's sending held for the owner (Config.sendHold).
	sendHold *sendHold
	// blocks is told the new mail of each sync (Config.Blocks).
	blocks *Blocks
	// reserved are the folder names at the top of the mailbox never listed.
	reserved []string

	mu      sync.Mutex
	account model.Account
	budget  Budget
	// broker lends this generation's connections; nil until the first is asked for. replaced is
	// the one a disconnect closed, whose leases still out the next broker counts (Broker.inherit).
	broker, replaced *Broker
	// watching ends the IDLE the watch waits in (DONE), on a disconnect or a retirement: its
	// connection, still in step, goes back to the closed broker, which logs it out and counts it
	// until the server has let it go. A server that does not answer DONE has it cut (Client.Idle).
	watching *watchStop
	// generation counts disconnects, so an operation does not open again what was closed under it.
	generation int
	// retired: replaced or removed, the syncer does nothing more.
	retired bool
	// downloads are the messages whose whole bodies are on their way now, each closed once its
	// download has ended (claimDownloads): a second fetch of one waits for it instead.
	downloads map[model.MessageID]chan struct{}
	// awaiting is how many fetches wait now for a body another fetch has on its way: a test's sign
	// that a fetch joined the one under way instead of asking the server again.
	awaiting int
	// synced is each folder as its last sync found it on the server: an IDLE that finds it
	// otherwise has a change to bring in (mail that came between the sync and the IDLE).
	synced map[model.FolderID]imap.FolderStatus
	// whole is each folder as the server showed it at the last sync that ended holding everything
	// of its window (whole): while it shows the same, nothing was added or removed since.
	whole map[model.FolderID]wholeFolder
	// aheadRate is the bytes a second fetching ahead's sets have come at (0 before the first).
	aheadRate float64
	// gmail: the server said it is Gmail (X-GM-EXT-1) when the folders were last read
	// (foldersRead).
	gmail, foldersRead bool
	// notify is the watch set's NOTIFY (notify.go).
	notify notifyState
	// wholeAtSync are the messages a sync kept whole as they came with their summaries, not yet
	// handed to the companion's intake (takeKeptAtSync).
	wholeAtSync []model.MessageID

	// afterSubmission, when set (by tests), runs once the server has taken a message and it is
	// recorded as taken; an error stops the run there, as a daemon stopping would.
	afterSubmission func() error
	// afterTaken, when set (by tests), runs as soon as the server has taken a message, before
	// anything is recorded.
	afterTaken func()
	// betweenBatches, when set (by tests), runs before each batch of new mail after the first.
	betweenBatches func()
	// sentWait, when set (by tests), is the wait between two looks in Sent for the copy Gmail files
	// itself, in place of time.After: a test fires it by hand.
	sentWait func(time.Duration) <-chan time.Time
	// indexRead, when set (by tests), is told how many held messages each page a reconcile reads
	// holds.
	indexRead func(n int)
}

// maxKeptAtSync bounds the messages kept whole at sync waiting for the intake: a sync of a large
// folder hands on the newest it kept, the rest wait for their open as every other body.
const maxKeptAtSync = 500

// keptAtSync notes the messages a sync kept whole, for the intake.
func (s *Syncer) keptAtSync(ids []model.MessageID) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.wholeAtSync = append(s.wholeAtSync, ids...)
	if over := len(s.wholeAtSync) - maxKeptAtSync; over > 0 {
		s.wholeAtSync = slices.Clone(s.wholeAtSync[over:])
	}
}

// takeKeptAtSync is the messages kept whole at sync since it was last asked.
func (s *Syncer) takeKeptAtSync() []model.MessageID {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.wholeAtSync
	s.wholeAtSync = nil
	return out
}

// NewSyncer is a syncer for c.Account.
func NewSyncer(c Config) *Syncer {
	s := &Syncer{
		store: c.Store, accounts: c.Accounts, lock: c.Lock, now: c.Now, idleTimeout: c.IdleTimeout,
		journal: c.Journal, changes: c.Changes, held: c.Held, folders: c.FoldersChanged, account: c.Account, protections: c.Protections,
		blocks: c.Blocks, synced: map[model.FolderID]imap.FolderStatus{}, whole: map[model.FolderID]wholeFolder{}, budget: c.Budget,
		reserved:  c.Reserved,
		batchSize: c.batch, pieceSize: c.batchPiece, indexPageSize: c.indexPage, renumberSize: c.renumberPage, renumberPages: c.maxRenumberPages, aheadNow: c.aheadClock, idleTimer: c.idleTimer, smtpWaits: c.smtpWaits, waits: c.waits, sendHold: ownSendHold(c.sendHold),
	}
	if s.budget.Total == 0 {
		s.budget = DaemonBudget
	}
	if s.lock == nil {
		s.lock = &accounts.Lock{}
	}
	if s.now == nil {
		s.now = time.Now
	}
	if s.aheadNow == nil {
		s.aheadNow = time.Now
	}
	if s.idleTimeout <= 0 {
		s.idleTimeout = IdleTimeout
	}
	return s
}

// Account is the account as the syncer has it now.
func (s *Syncer) Account() model.Account {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.account
}

// Update takes the same account with new settings that need no new connection (a display name).
func (s *Syncer) Update(a model.Account) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if a.ID == s.account.ID {
		s.account = a
	}
}

// SyncFolders reads the server's folders into the store. Known folders keep their id, messages
// and favourite mark. A kind the account lacks (Sent, Drafts, Trash, Junk, Archive) gets a folder
// here, made on the server the first time something goes to it.
func (s *Syncer) SyncFolders(ctx context.Context) error {
	return s.inTurn(ctx, RoleSync, func(ctx context.Context, c *imap.Client) error {
		return s.refreshFolders(ctx, c)
	})
}

// tell passes a change on, when there is one and someone to tell.
func (s *Syncer) tell(c Change) {
	if s.changes != nil && !c.empty() {
		s.changes(c)
	}
}

// dropFolder drops everything held from a renumbered folder, and tells it.
func (s *Syncer) dropFolder(ctx context.Context, folder model.FolderID, uidValidity uint32) error {
	_, err := s.dropFolderIf(ctx, folder, uidValidity, func() (bool, error) {
		return true, s.store.DropFolderMessages(ctx, folder, uidValidity)
	})
	return err
}

// dropFolderFrom is dropFolder outside the account's turn (a search), for a renumbering seen
// against the folder numbered was: nothing is dropped once the folder is numbered otherwise (a sync
// renumbered it meanwhile, store.DropFolderMessagesFrom). It answers whether it was dropped.
func (s *Syncer) dropFolderFrom(ctx context.Context, folder model.FolderID, was, uidValidity uint32) (bool, error) {
	return s.dropFolderIf(ctx, folder, uidValidity, func() (bool, error) {
		return s.store.DropFolderMessagesFrom(ctx, folder, was, uidValidity)
	})
}

// dropFolderIf tells what drop dropped of the folder, as it was held before.
func (s *Syncer) dropFolderIf(ctx context.Context, folder model.FolderID, uidValidity uint32, drop func() (bool, error)) (bool, error) {
	gone, err := heldIDs(ctx, s.store, folder, s.indexPageRows())
	if err != nil {
		return false, err
	}
	threads, err := s.store.ThreadsLeaving(ctx, gone)
	if err != nil {
		return false, storeErr(err)
	}
	dropped, err := drop()
	if err != nil || !dropped {
		return false, storeErr(err)
	}
	s.tell(Change{Folder: folder, Removed: gone, Threads: threads})
	return true, nil
}

// idsOf is the ids of a folder index, in uid order.
func idsOf(index map[uint32]model.MessageID) []model.MessageID {
	out := make([]model.MessageID, 0, len(index))
	for _, uid := range uidsOf(index) {
		out = append(out, index[uid])
	}
	return out
}

// Inbox is the account's Inbox, its folders read first when the store has none.
func (s *Syncer) Inbox(ctx context.Context) (model.Folder, error) {
	if f, ok, err := s.inboxHeld(ctx); err != nil || ok {
		return f, err
	}
	if err := s.SyncFolders(ctx); err != nil {
		return model.Folder{}, err
	}
	if f, ok, err := s.inboxHeld(ctx); err != nil || ok {
		return f, err
	}
	return model.Folder{}, ErrNoSuchFolder
}

func (s *Syncer) inboxHeld(ctx context.Context) (model.Folder, bool, error) {
	return heldInbox(ctx, s.store, s.Account().ID)
}

// heldInbox is the account's Inbox as the store holds it; false when it holds none.
func heldInbox(ctx context.Context, st *store.Store, account model.AccountID) (model.Folder, bool, error) {
	folders, err := st.Folders(ctx, account)
	if err != nil {
		return model.Folder{}, false, storeErr(err)
	}
	for _, f := range folders {
		if f.Kind == model.FolderInbox {
			return f, true, nil
		}
	}
	return model.Folder{}, false, nil
}

// FetchBody fetches and keeps a message's whole body, without marking it read.
func (s *Syncer) FetchBody(ctx context.Context, message model.MessageID) error {
	_, err := s.TakeBody(ctx, message)
	return err
}

// TakeBody is FetchBody, with what it kept (nothing for a body held). It is the owner's: on a
// connection of the owner's, beside whatever the account's background work is doing.
func (s *Syncer) TakeBody(ctx context.Context, message model.MessageID) (kept, error) {
	return s.takeWhole(ctx, message, RoleOwner)
}

// prefetchBody fetches and keeps the body of a message not opened when it is at most limit bytes
// (errBodyTooLarge when over). The body is read in ranges of prefetchChunk, each in a turn of the
// account of its own, so a command waits for one range at most, until a short range; each range
// after the first starts prefetchOverlap bytes back, and those bytes must be the same as read
// before. The server's size is exact (RFC 3501 › 2.3.4): one over limit ends it at once, and a
// body whose bytes come to another length, or that changed between ranges, is errUnfitAhead (its
// server gives it otherwise than whole and the same each time; it comes when it is opened). A
// server that answers the whole message for the first range gives it at once; NIL is the end only
// where the size given says so. A SELECT the server refuses is a folderRefusal. What was read is
// held to limit, and an empty body is never kept.
func (s *Syncer) prefetchBody(ctx context.Context, message model.MessageID, limit int) (kept, error) {
	limit = max(limit, 1)
	var data []byte
	size, sized := 0, false
	for first := true; ; first = false {
		if !first && !mayGoOn(ctx) {
			// Fetching ahead was turned off, or the connection turned metered: nothing partial kept.
			return kept{}, errAheadStopped
		}
		var part []byte
		whole, held, ended := false, false, false
		from := max(0, len(data)-prefetchOverlap)
		err := s.inTurn(ctx, RoleAhead, func(ctx context.Context, c *imap.Client) error {
			row, folder, isHeld, err := s.bodyTarget(ctx, message)
			if err != nil || isHeld {
				held = isHeld
				return err
			}
			if _, err := c.Select(ctx, folder.Path); err != nil {
				return selectErr(err)
			}
			if first {
				n, given, err := c.Size(ctx, row.UID)
				if err != nil {
					return imapErr(err)
				}
				if given && n > limit {
					return errBodyTooLarge
				}
				size, sized = n, given
			}
			part, whole, err = c.BodyRange(ctx, row.UID, from, prefetchChunk)
			if errors.Is(err, imap.ErrRangeNil) && !first && sized && from+prefetchOverlap == size {
				ended = true
				return nil
			}
			return imapErr(err)
		})
		if err != nil || held {
			return kept{}, err
		}
		if ended {
			break
		}
		switch {
		case whole:
			data = part
		case first:
			data = part
		default:
			if len(part) < len(data)-from || !bytes.Equal(part[:len(data)-from], data[from:]) {
				return kept{}, errUnfitAhead
			}
			data = append(data, part[len(data)-from:]...)
		}
		if len(data) > limit {
			return kept{}, errBodyTooLarge
		}
		if sized && len(data) > size {
			// Past the size given: no need to read on to know it disagrees.
			return kept{}, errUnfitAhead
		}
		if whole || len(part) < prefetchChunk {
			break
		}
	}
	if len(data) == 0 {
		return kept{}, errEmptyBody
	}
	if sized && len(data) != size {
		return kept{}, errUnfitAhead
	}
	var k kept
	err := s.exclusive(ctx, func(ctx context.Context) error {
		row, folder, held, err := s.bodyTarget(ctx, message)
		if err != nil || held {
			return err
		}
		k, err = keepWholeAhead(ctx, s.store, s.protections, s.Account(), row, folder.Kind, data, aheadTell(s.tell))
		return err
	})
	return k, err
}

// prefetchOverlap is how many bytes of what was read each later range reads again, to see that
// the server gives the same message each time.
const prefetchOverlap = 64

// errEmptyBody is a message the server answered with no bytes: no body is kept for it.
var errEmptyBody = &SyncError{Kind: KindIMAP, Err: &imap.Error{Kind: imap.KindNo, Text: "The server gave the message empty"}}

// errUnfitAhead is a message whose body the server does not give the same and whole each time:
// it is not fetched ahead again (store.MarkUnfitAhead).
// (A plain error: a SyncError matches every other of its kind with errors.Is.)
var errUnfitAhead = errors.New("mail: the server gave the message otherwise than whole")

// folderRefusal is a folder the server would not open for a body (a NO or BAD to its SELECT:
// NONEXISTENT, NOPERM): the folder's other messages are not asked for in that pass.
type folderRefusal struct{ err error }

func (f *folderRefusal) Error() string { return f.err.Error() }
func (f *folderRefusal) Unwrap() error { return f.err }

// selectErr is a SELECT's failure: a refusal of the folder, or any other failure as imapErr.
func selectErr(err error) error {
	var ie *imap.Error
	if errors.As(err, &ie) && (ie.Kind == imap.KindNo || ie.Kind == imap.KindBad || ie.Kind == imap.KindFolderMissing) &&
		!slices.Contains(throttleCodes, ie.Code) {
		return &folderRefusal{err: imapErr(err)}
	}
	return imapErr(err)
}

// bodyTarget is the message whose body is to be fetched, and its folder; held when its body is.
func (s *Syncer) bodyTarget(ctx context.Context, message model.MessageID) (model.MessageRow, model.Folder, bool, error) {
	row, err := s.store.Message(ctx, message)
	if err != nil {
		return model.MessageRow{}, model.Folder{}, false, storeErr(err)
	}
	if row.Account != s.Account().ID {
		return model.MessageRow{}, model.Folder{}, false, ErrNoSuchMessage
	}
	if row.HasBody {
		return row, model.Folder{}, true, nil
	}
	if row.UID == 0 {
		return model.MessageRow{}, model.Folder{}, false, ErrNotOnServer
	}
	folder, err := s.store.Folder(ctx, row.Folder)
	if err != nil {
		return model.MessageRow{}, model.Folder{}, false, storeErr(err)
	}
	// Its uid is JMAP's, not the server's, until the folder is renumbered (leaveJMAP).
	if numbered, err := s.numberedByJMAP(ctx, row.Folder); err != nil {
		return model.MessageRow{}, model.Folder{}, false, err
	} else if numbered {
		return model.MessageRow{}, model.Folder{}, false, errNumberedByJMAP
	}
	return row, folder, false, nil
}

// kept is what a body fetched came to: the bytes written (the message's and its twins'), and the
// messages given a body, the message first.
type kept struct {
	bytes int
	ids   []model.MessageID
}

// keepWhole keeps raw as the body of the message, in a folder of kind, and of its twins (the same
// mail in another folder, as Gmail's labels and All Mail show it), so one mail is fetched once:
// each learnt from in its own folder, and each whose list facts the body changed told. A twin not
// kept is fetched when it is opened.
func keepWhole(ctx context.Context, st *store.Store, p *Protections, account model.Account, row model.MessageRow,
	kind model.FolderKind, raw []byte, tell func(Change)) (kept, error) {
	return keepWholeBy(ctx, st, p, account, row, kind, raw, tell, p.bodyFactsOf)
}

// keepWholeAhead is keepWhole for a body fetched ahead: read with decryption off (aheadFacts).
func keepWholeAhead(ctx context.Context, st *store.Store, p *Protections, account model.Account, row model.MessageRow,
	kind model.FolderKind, raw []byte, tell func(Change)) (kept, error) {
	return keepWholeBy(ctx, st, p, account, row, kind, raw, tell, p.aheadFacts)
}

// factsOf is how a body is read for what the store keeps of it.
type factsOf func(ctx context.Context, account model.Account, row model.MessageRow, raw []byte) (store.BodyFacts, model.OpenedMessage)

func keepWholeBy(ctx context.Context, st *store.Store, p *Protections, account model.Account, row model.MessageRow,
	kind model.FolderKind, raw []byte, tell func(Change), read factsOf) (kept, error) {
	if err := keepOne(ctx, st, p, account, row, kind, raw, tell, read); err != nil {
		return kept{}, storeErr(err)
	}
	k := kept{bytes: len(raw), ids: []model.MessageID{row.ID}}
	twins, err := st.BodyTwins(ctx, row.ID)
	if err != nil {
		return k, nil
	}
	for _, t := range twins {
		twin, err := st.Message(ctx, t)
		if err != nil {
			continue
		}
		folder, err := st.Folder(ctx, twin.Folder)
		if err != nil || keepOne(ctx, st, p, account, twin, folder.Kind, raw, tell, read) != nil {
			continue
		}
		k.bytes += len(raw)
		k.ids = append(k.ids, t)
	}
	return k, nil
}

// keepOne keeps raw as the row's body, read as read reads it, learns from it, and tells the row
// when what the list shows of it changed.
func keepOne(ctx context.Context, st *store.Store, p *Protections, account model.Account, row model.MessageRow,
	kind model.FolderKind, raw []byte, tell func(Change), read factsOf) error {
	facts, opened := read(ctx, account, row, raw)
	if err := st.SetBody(ctx, row.ID, raw, facts); err != nil {
		return err
	}
	p.learn(ctx, account, opened, kind)
	if after, err := st.Message(ctx, row.ID); err == nil && shown(row) != shown(after) {
		tell(Change{Folder: after.Folder, Changed: []model.MessageID{row.ID}})
	}
	return nil
}

// Idle waits on the folder (IDLE, on a connection of its own, outside the account's turn) for up
// to the idle timeout; true when the folder changed. A ctx that ends ends the wait, false.
func (s *Syncer) Idle(ctx context.Context, folder model.FolderID) (bool, error) {
	w, err := s.IdleWith(ctx, folder, nil)
	return w.changed, err
}

// sawFolder keeps the folder's status as a sync found it.
func (s *Syncer) sawFolder(folder model.FolderID, status imap.FolderStatus) {
	s.mu.Lock()
	defer s.mu.Unlock()
	status.HighestModSeq = 0
	s.synced[folder] = status
}

// wholeFolder is a folder as the server showed it when a sync ended holding everything of its
// window from windowStart on.
type wholeFolder struct {
	uidValidity, uidNext uint32
	exists               int
	windowStart          time.Time
	// held is how many of the folder's messages the store held numbered then.
	held int
}

// heldWhole keeps that a sync of the folder, as status shows it, ended holding everything of its
// window from windowStart on.
func (s *Syncer) heldWhole(ctx context.Context, folder model.FolderID, status imap.FolderStatus, windowStart time.Time) {
	held, err := s.store.FolderNumbered(ctx, folder)
	if err != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.whole[folder] = wholeFolder{uidValidity: status.UIDValidity, uidNext: status.UIDNext, exists: status.Exists,
		windowStart: windowStart, held: held}
}

// forgetWhole forgets that the folder was held whole: its sync looks for new mail.
func (s *Syncer) forgetWhole(folder model.FolderID) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.whole, folder)
}

// unchangedSince is whether nothing was added to or removed from the folder since a sync held all
// of it, its window is no wider and the store holds as many of it: the server shows the same
// UIDVALIDITY, EXISTS and UIDNEXT. An expunge lowers EXISTS, a new message raises UIDNEXT, and
// UIDNEXT never goes back under one UIDVALIDITY (RFC 3501 › 2.3.1.1), so the set of uids is the
// one the sync held. A server that gives no UIDNEXT tells nothing; a message the store lost
// meanwhile (removed here only) is looked for again.
func (s *Syncer) unchangedSince(ctx context.Context, folder model.FolderID, status imap.FolderStatus, windowStart time.Time) bool {
	s.mu.Lock()
	w, ok := s.whole[folder]
	s.mu.Unlock()
	if !ok || status.UIDNext == 0 || w.uidValidity != status.UIDValidity || w.uidNext != status.UIDNext ||
		w.exists != status.Exists || windowStart.Before(w.windowStart) {
		return false
	}
	held, err := s.store.FolderNumbered(ctx, folder)
	return err == nil && held == w.held
}

// grownSince is whether the folder only grew since a sync held all of it: the same UIDVALIDITY, a
// window no wider, nothing removed by this sync (removed) and the store holding as many of it, so
// only uids from the UIDNEXT then (from) can be new. A server that gives no UIDNEXT tells nothing.
func (s *Syncer) grownSince(ctx context.Context, folder model.FolderID, status imap.FolderStatus, windowStart time.Time,
	removed int) (from uint32, grown bool) {
	s.mu.Lock()
	w, ok := s.whole[folder]
	s.mu.Unlock()
	if !ok || removed > 0 || status.UIDNext == 0 || w.uidNext == 0 || w.uidValidity != status.UIDValidity ||
		windowStart.Before(w.windowStart) {
		return 0, false
	}
	held, err := s.store.FolderNumbered(ctx, folder)
	return w.uidNext, err == nil && held == w.held
}

// changedSinceSync is whether the folder is not as its last sync found it (a sync this syncer
// never ran tells nothing).
func (s *Syncer) changedSinceSync(folder model.FolderID, status imap.FolderStatus) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	seen, ok := s.synced[folder]
	return ok && (seen.UIDValidity != status.UIDValidity || seen.UIDNext != status.UIDNext || seen.Exists != status.Exists)
}

// Disconnect logs out every connection kept and ends the IDLE the watch waits in (the server may
// have stopped answering: one that does not answer is cut); those lent out are logged out when
// returned, and the next operation opens anew.
func (s *Syncer) Disconnect() {
	s.mu.Lock()
	s.generation++
	b, watching := s.broker, s.watching
	s.broker, s.watching = nil, nil
	if b != nil {
		s.replaced = b
	}
	s.notify.covered = nil
	s.mu.Unlock()
	if watching != nil {
		watching.stop()
	}
	if b != nil {
		b.Close()
	}
}

// Retire stops the syncer for good, at once: the operation under way fails at its next server
// call and is not run again, none follows, and nothing waits for a server that stopped answering.
func (s *Syncer) Retire() {
	s.mu.Lock()
	s.retired = true
	s.generation++
	b, watching := s.broker, s.watching
	s.broker, s.watching = nil, nil
	if b != nil {
		// Kept for the syncer that takes this one's place (succeed).
		s.replaced = b
	}
	s.notify.covered = nil
	s.mu.Unlock()
	if watching != nil {
		watching.stop()
	}
	if b != nil {
		b.Close()
	}
}

// succeed takes the place of prev, retired: the broker prev closed last, whose leases still out
// this syncer's broker counts until they are returned (Broker.inherit), as after a disconnect, so
// the account stays within one budget across the change.
func (s *Syncer) succeed(prev *Syncer) {
	prev.mu.Lock()
	b := prev.replaced
	prev.replaced = nil
	prev.mu.Unlock()
	if b == nil {
		return
	}
	s.mu.Lock()
	s.replaced = b
	s.mu.Unlock()
}

// isCurrent is whether an operation begun at generation opened may still go on.
func (s *Syncer) isCurrent(opened int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.retired && s.generation == opened
}

func closedErr() error { return &SyncError{Kind: KindIMAP, Err: &imap.Error{Kind: imap.KindNet}} }

// logOut sends LOGOUT and returns once the server has closed the connection, or closes it when
// giveUp's wait ends first.
func logOut(c *imap.Client, giveUp func(cut func()) (stop func() bool)) {
	stop := giveUp(func() { _ = c.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), logoutWait)
	defer cancel()
	c.LogoutAwaitingClose(ctx)
	stop()
}

// afterLogoutWait calls cut after logoutWait: how long a LOGOUT is given.
func afterLogoutWait(cut func()) (stop func() bool) { return time.AfterFunc(logoutWait, cut).Stop }

// connect opens a connection and signs in, while nothing disconnected the account (generation
// opened); one that comes up after a disconnect or a retirement is logged out, not kept.
func (s *Syncer) connect(ctx context.Context, opened int) (*imap.Client, error) {
	a := s.Account()
	at, ok := accounts.Endpoint(a.IMAP)
	if !ok {
		return nil, &SyncError{Kind: KindIMAP, Err: &imap.Error{Kind: imap.KindNet, Net: accounts.ErrUnknownSecurity}}
	}
	cred, err := s.accounts.Credentials(ctx, a)
	if err != nil {
		return nil, credentialErr(err)
	}
	// Its server's asks to wait are logged with the account.
	c, err := imap.Connect(retry.WithAccount(ctx, string(a.ID)), at, s.accounts.TLS)
	if err != nil {
		return nil, imapErr(err)
	}
	if s.waits != nil {
		c.WaitOn(s.waits)
	}
	if s.idleTimer != nil {
		c.TimeIdlesWith(s.idleTimer)
	}
	err = signInRenewing(ctx, s.accounts, a, cred, func(cred accounts.Credential) error {
		return accounts.SignInIMAP(ctx, c, a, cred)
	}, imapRefused)
	if err != nil {
		logOut(c, afterLogoutWait)
		return nil, imapErr(err)
	}
	if !s.isCurrent(opened) {
		logOut(c, afterLogoutWait)
		return nil, closedErr()
	}
	return c, nil
}

// brokerNow is the broker of this generation, made on first use; nil once retired.
func (s *Syncer) brokerNow() *Broker {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.retired {
		return nil
	}
	if s.broker == nil {
		opened := s.generation
		s.broker = NewBroker(func(ctx context.Context) (*imap.Client, error) { return s.connect(ctx, opened) }, s.budget, s.now)
		if s.replaced != nil {
			s.broker.inherit(s.replaced)
			s.replaced = nil
		}
	}
	return s.broker
}

// Wake opens the owner's connection first (Broker.Wake), with shown selected, the Inbox when shown
// is none or not this account's.
func (s *Syncer) Wake(ctx context.Context, shown model.FolderID) {
	f, err := s.store.Folder(ctx, shown)
	if shown == 0 || err != nil || f.Account != s.Account().ID {
		inbox, held, err := heldInbox(ctx, s.store, s.Account().ID)
		if err != nil || !held {
			return
		}
		f = inbox
	}
	if b := s.brokerNow(); b != nil {
		b.Wake(ctx, f.Path)
	}
}

// isRetired is whether the syncer was retired.
func (s *Syncer) isRetired() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.retired
}

// withLease runs body on a connection lent for r's work. A kept connection that turns out to be
// closed (the server let it go while it was unused) is not kept, and body runs once more on
// another. How long the lease was waited for is added to ctx's waits (connwait.go).
func (s *Syncer) withLease(ctx context.Context, r Role, body func(context.Context, *imap.Client) error) error {
	return s.withLeaseIn(ctx, r, "", true, func(ctx context.Context, l *Lease) error {
		err := body(ctx, l.Client())
		// What body selected is its own: the next lease selects again.
		l.Selected("")
		return err
	})
}

// withLeaseIn is withLease for work in folder (a path): a connection with it selected is lent
// when one is kept, and what body selects stays for the next user of the folder. again: body runs
// once more on another connection when a kept one turns out closed.
func (s *Syncer) withLeaseIn(ctx context.Context, r Role, folder string, again bool, body func(context.Context, *Lease) error) error {
	return s.leased(ctx, r, folder, apart, func() bool { return again }, body)
}

// inTurn is withLease in the account's turn (exclusive), taken once the connection is had: work
// waiting for a connection never holds the turn, so the owner's queued changes never wait behind
// a wait for a connection.
func (s *Syncer) inTurn(ctx context.Context, r Role, body func(context.Context, *imap.Client) error) error {
	return s.leased(ctx, r, "", awaitsTurn, func() bool { return true }, func(ctx context.Context, l *Lease) error {
		err := body(ctx, l.Client())
		l.Selected("")
		return err
	})
}

// inHeldTurn is withLease for work that holds the account's turn already (the queue's run): its
// lease is served first and never waits on work that waits for the turn (Broker.roomFor).
func (s *Syncer) inHeldTurn(ctx context.Context, r Role, body func(context.Context, *imap.Client) error) error {
	return s.leased(ctx, r, "", holdsTurn, func() bool { return true }, func(ctx context.Context, l *Lease) error {
		err := body(ctx, l.Client())
		l.Selected("")
		return err
	})
}

// leased runs body on a connection lent for r's work in folder ("" for none), in the account's
// turn when at is awaitsTurn, taken only once the connection is had. A kept connection that turns out
// closed (the server let it go while it was unused) is not kept, and body runs once more on
// another when again says so (asked after the failure). How long the lease was waited for is added
// to ctx's waits (connwait.go).
func (s *Syncer) leased(ctx context.Context, r Role, folder string, at turnPlace, again func() bool, body func(context.Context, *Lease) error) error {
	ctx = model.TurnOf(ctx)
	if retry.IsPaced(ctx) {
		var err error
		if ctx, err = s.pace(ctx, at); err != nil {
			return err
		}
	}
	turn := at == awaitsTurn
	s.mu.Lock()
	opened := s.generation
	s.mu.Unlock()
	for try := 0; ; try++ {
		b := s.brokerNow()
		if b == nil {
			return closedErr()
		}
		started := time.Now()
		// Tried again: a kept connection turned out dead, so this one is opened anew.
		l, err := b.borrowAs(ctx, r, folder, at, try > 0)
		waited(ctx, started)
		if err != nil {
			return err
		}
		fresh := l.fresh
		ran := !turn
		if turn {
			err = s.exclusive(ctx, func(ctx context.Context) error {
				ran = true
				return body(ctx, l)
			})
		} else {
			err = body(ctx, l)
		}
		if !ran {
			// The turn was not had (cancelled, retired): the connection is as it was lent.
			l.Return(nil)
			return err
		}
		l.Return(err)
		if fresh || try > 0 || !breaks(err) || !s.isCurrent(opened) || ctx.Err() != nil || !again() {
			return err
		}
	}
}

// pace waits for the place of work nobody waits for (retry.Paced) on a server that asked to wait,
// before it has a connection or the account's turn, and answers the ctx the work runs on, its
// commands unpaced: none waits for its place with the turn held, the owner's work behind it. Work
// that holds the turn already (at) waits for none.
func (s *Syncer) pace(ctx context.Context, at turnPlace) (context.Context, error) {
	if e, ok := accounts.Endpoint(s.Account().IMAP); ok && at != holdsTurn {
		waits := s.waits
		if waits == nil {
			waits = retry.Shared
		}
		if err := waits.Pace(ctx, imap.ServerName(e)); err != nil {
			return ctx, &SyncError{Kind: KindCancelled, Err: err}
		}
	}
	return retry.Unpaced(ctx), nil
}

func breaks(err error) bool {
	var se *SyncError
	return errors.As(err, &se) && se.breaksConnection()
}

// exclusive runs body with no other operation of this account in between, by this syncer or
// any other the account has (a SELECT of another folder would pull the rug from under it; two
// queues run at once could send a message twice).
func (s *Syncer) exclusive(ctx context.Context, body func(context.Context) error) error {
	ctx = model.WithMailbox(model.TurnOf(ctx), s.Account())
	started := time.Now()
	if err := takeTurn(ctx, s.lock); err != nil {
		return &SyncError{Kind: KindCancelled, Err: err}
	}
	waited(ctx, started)
	defer s.lock.Release()
	s.mu.Lock()
	retired := s.retired
	s.mu.Unlock()
	if retired {
		return closedErr()
	}
	return body(ctx)
}
