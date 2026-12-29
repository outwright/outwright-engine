// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"context"
	"net/http"
	"sync"
	"time"

	"github.com/outwright/outwright-engine/adapters/retry"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/accounts"
	"github.com/outwright/outwright-engine/store"
)

// graphUIDValidity is every Graph folder's uid_validity: the engine numbers a Graph folder's
// messages itself, so a folder synced over IMAP before has another and starts over.
const graphUIDValidity uint32 = 1

// mailSyncer is one account's mail kept in step with its server, over the account's protocol:
// what the coordinator, the queue and the commands ask of a syncer.
type mailSyncer interface {
	Account() model.Account
	Update(a model.Account)
	SyncFolders(ctx context.Context) error
	SyncFolder(ctx context.Context, folder model.FolderID) error
	Inbox(ctx context.Context) (model.Folder, error)
	FetchBody(ctx context.Context, message model.MessageID) error
	TakeBody(ctx context.Context, message model.MessageID) (kept, error)
	// FetchAhead fetches ahead the bodies of ids, messages of folder not opened, as ask says
	// (ahead.go).
	FetchAhead(ctx context.Context, folder model.FolderID, ids []model.MessageID, ask aheadAsk) (int, error)
	Older(ctx context.Context, folder model.FolderID, atLeast int) (bool, error)
	RunActions(ctx context.Context) error
	SearchServer(ctx context.Context, q ServerQuery, limit int) ([]model.MessageID, error)
	ForgetFound(ctx context.Context, ids []model.MessageID) ([]model.MessageID, error)
	Idle(ctx context.Context, folder model.FolderID) (bool, error)
	ServerID(ctx context.Context) (map[string]string, error)
	MessagesUnder(ctx context.Context, path, delimiter string) (int, error)
	FetchNewInvitations(ctx context.Context, folder model.FolderID) error
	Disconnect()
	Retire()
}

var (
	_ mailSyncer = (*Syncer)(nil)
	_ mailSyncer = (*GraphSyncer)(nil)
	_ mailSyncer = (*JMAPSyncer)(nil)
)

// GraphSyncer keeps one account's store in step with its mail over Microsoft Graph, as Syncer
// does over IMAP: folders, the window's mail, bodies on request and the owner's queued changes.
// Its operations take the account's turn (its Lock), and its Graph client is the account's Graph
// token's (accounts.GraphClient).
type GraphSyncer struct {
	store       *store.Store
	accounts    *accounts.Service
	lock        *accounts.Lock
	now         func() time.Time
	idleTimeout time.Duration
	journal     Journal
	changes     func(Change)
	held        func(time.Time)
	// smtpWaits are the SMTP servers' pauses (Config.smtpWaits).
	smtpWaits *retry.Waits
	// sendHold is the account's sending held for the owner (Config.sendHold).
	sendHold    *sendHold
	folders     func(added, changed, removed []model.FolderID)
	protections *Protections
	// blocks is told the new mail of each sync (Config.Blocks).
	blocks *Blocks
	// reserved are the folder names at the top of the mailbox never listed.
	reserved []string
	// base is where the account's provider has its Graph ("https://…/v1.0/").
	base string
	// http, when set (by tests), is the client Graph is spoken with.
	http *http.Client
	// afterRows is the test hook run once a sync has stored new rows.
	afterRows func()

	mu      sync.Mutex
	account model.Account
	retired bool
	// mailGrantedAt is when a fresh token last said mail is granted (mailErr); zero for never.
	mailGrantedAt time.Time
	// twinsChecked are the folders whose messages held under two Graph ids were let go of this run.
	twinsChecked map[model.FolderID]bool
	// toOpen are new signed messages whose bodies tell whether they carry files (openSigned).
	toOpen []model.MessageID
	// outside is where each folder's walk through its held mail from before the window stands
	// (followOutside): each sync follows the next part, round to the newest again after the oldest.
	outside map[model.FolderID]store.HeldPlace
	// outsideSize is Config's outsideWindow.
	outsideSize int
	// pageLimit is Config's graphPages.
	pageLimit int
	// reportTries is Config's reportTries.
	reportTries int
}

// NewGraphSyncer is a Graph syncer for c.Account, its Graph at base.
func NewGraphSyncer(c Config, base string) *GraphSyncer {
	s := &GraphSyncer{
		store: c.Store, accounts: c.Accounts, lock: c.Lock, now: c.Now, idleTimeout: c.IdleTimeout,
		journal: c.Journal, changes: c.Changes, held: c.Held, folders: c.FoldersChanged, protections: c.Protections,
		base: base, account: c.Account, blocks: c.Blocks, reserved: c.Reserved, smtpWaits: c.smtpWaits,
		sendHold:    ownSendHold(c.sendHold),
		outsideSize: c.outsideWindow, pageLimit: c.graphPages, reportTries: c.reportTries,
	}
	if s.lock == nil {
		s.lock = &accounts.Lock{}
	}
	if s.now == nil {
		s.now = time.Now
	}
	if s.idleTimeout <= 0 {
		s.idleTimeout = IdleTimeout
	}
	return s
}

// Account is the account as the syncer has it now.
func (s *GraphSyncer) Account() model.Account {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.account
}

// Update takes the same account with new settings that need no new syncer (a display name).
func (s *GraphSyncer) Update(a model.Account) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if a.ID == s.account.ID {
		s.account = a
	}
}

// RunActions sends the queued changes in order, as Syncer's does. Nothing queued asks Graph
// nothing.
func (s *GraphSyncer) RunActions(ctx context.Context) error {
	// The owner's queue takes no place among what is spaced.
	ctx = retry.Unpaced(ctx)
	return s.exclusive(queueTurn(ctx), func(ctx context.Context) error {
		refusal, err := s.runQueue(ctx)
		if err != nil {
			return err
		}
		return refusal
	})
}

// runQueue runs the account's queue over Graph: the first refusal, or an error that ended the run.
func (s *GraphSyncer) runQueue(ctx context.Context) (refusal error, err error) {
	// The queue is the owner's own: never spaced, whatever sync sends it.
	ctx = retry.Unpaced(ctx)
	a := s.Account()
	pending, err := s.store.Pending(ctx, a.ID, 1)
	if err != nil || len(pending) == 0 {
		return nil, storeErr(err)
	}
	c, err := s.client(ctx)
	if err != nil {
		return nil, err
	}
	return runPending(ctx, s.store, a.ID, func() (*runner, error) {
		r, err := newRunner(ctx, s.host(), a, s.now(), s.isCurrent)
		if err != nil {
			return nil, err
		}
		r.ops = newGraphOps(r, s, c)
		return r, nil
	})
}

func (s *GraphSyncer) host() *queueHost {
	return &queueHost{lock: s.lock, store: s.store, accounts: s.accounts, protections: s.protections, journal: s.journal,
		changes: s.changes, held: s.held, folders: s.folders, smtpWaits: s.smtpWaits, sendHold: s.sendHold,
		reportTries: s.reportTries}
}

// isCurrent is whether the syncer may go on: not retired.
func (s *GraphSyncer) isCurrent() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.retired
}

// Disconnect drops what the syncer keeps open: Graph keeps no connection of the syncer's.
func (s *GraphSyncer) Disconnect() {}

// Retire stops the syncer for good: it does nothing more.
func (s *GraphSyncer) Retire() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.retired = true
}
