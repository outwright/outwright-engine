// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/outwright/outwright-engine/adapters/jmap"
	"github.com/outwright/outwright-engine/adapters/retry"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/accounts"
	"github.com/outwright/outwright-engine/services/failure"
	"github.com/outwright/outwright-engine/store"
)

// Mail over JMAP (RFC 8620, RFC 8621), as the protocol was designed: state-based. A folder's mail
// is brought in step by asking what changed since the Email state it was last in step at
// (Email/changes), and only what changed is asked for (Email/get in batches); a state the server
// can no longer tell from is answered by asking for the folder's window again, what is held kept
// by its Email id. Bodies are each message's raw form, downloaded by its blob id, several side by
// side within the session's limits; an open shows the text parts' values first. New mail is
// watched for on the event source (RFC 8620 §7.3). The session is the account's
// (accounts.Service.JMAP), shared with every service that speaks JMAP.

const (
	// jmapUIDValidity is every JMAP folder's uid_validity: the engine numbers a JMAP folder's
	// messages itself, so a folder synced over IMAP before has another and starts over.
	jmapUIDValidity uint32 = 1
	// jmapDelimiter joins a JMAP folder's path: a Mailbox's parents' names (graphSegment each).
	jmapDelimiter = "/"
	// maxJMAPBody is the largest message body read: IMAP's message limit.
	maxJMAPBody = 64 << 20
	// maxJMAPChanges is the most ids one Email/changes is asked for; maxChangeRounds bounds the
	// rounds one sync of a folder takes, the next sync going on from the state kept.
	maxJMAPChanges  = 500
	maxChangeRounds = 100
	// maxJMAPFolderDepth is how deep a mailbox's parents are followed for its path.
	maxJMAPFolderDepth = 64
	// jmapPing is how often the event source is asked to ping: a stream quieter than that (and
	// the adapter's slack) is taken as broken. An account whose streams are cut for being quiet
	// asks for less (SettingEventSourcePing), never under jmapPingLeast, the shortest Stalwart
	// sends.
	jmapPing      = 5 * time.Minute
	jmapPingLeast = 30 * time.Second
	// jmapCutAgree is how near two cuts' quiet must be to tell a limit on quiet connections (which
	// cuts at the same quiet each time) from a network that broke by chance.
	jmapCutAgree = 5 * time.Second
)

// maxJMAPWindow is the most messages a folder's window is asked for (page after page), and the
// most messages held from another protocol matched in one round.
const maxJMAPWindow = 5000

// window is maxJMAPWindow, or the syncer's own (Config.jmapWindow).
func (s *JMAPSyncer) window() int {
	if s.windowSize > 0 {
		return s.windowSize
	}
	return maxJMAPWindow
}

// indexPageRows is how many held Emails a pass compares with the server at a time.
func (s *JMAPSyncer) indexPageRows() int {
	if s.indexPageSize > 0 {
		return s.indexPageSize
	}
	return defaultIndexPage
}

// jmapKinds are the kinds of the mailboxes' roles (RFC 8621 §2, IANA's IMAP mailbox name
// attributes); any other mailbox is a plain one.
var jmapKinds = map[string]model.FolderKind{
	"inbox": model.FolderInbox, "sent": model.FolderSent, "drafts": model.FolderDrafts,
	"trash": model.FolderTrash, "junk": model.FolderJunk, "archive": model.FolderArchive,
}

// JMAPSyncer keeps one account's store in step with its mail over JMAP, as Syncer does over IMAP:
// folders, the window's mail, bodies, the owner's queued changes (sends by SMTP submission), and
// new mail watched for on the event source.
type JMAPSyncer struct {
	store       *store.Store
	accounts    *accounts.Service
	lock        *accounts.Lock
	now         func() time.Time
	idleTimeout time.Duration
	journal     Journal
	log         *slog.Logger
	changes     func(Change)
	held        func(time.Time)
	// smtpWaits are the SMTP servers' pauses (Config.smtpWaits).
	smtpWaits *retry.Waits
	// windowSize, indexPageSize, watchRetry and watchRetryMax are Config's jmapWindow, indexPage,
	// jmapWatchRetry and jmapWatchRetryMax.
	windowSize, indexPageSize int
	// beforeRows is Config's beforeRows.
	beforeRows                func(model.Account)
	watchRetry, watchRetryMax time.Duration
	// sendHold is the account's sending held for the owner (Config.sendHold).
	sendHold *sendHold
	// watchWait is the wait before the event source is opened again; nil is a real timer (a
	// test's hand-fired one).
	watchWait func(time.Duration) <-chan time.Time
	// tokenRefused: a call's token was refused and dropped (accounts.JMAPRefused), a renewed one
	// worth a try (exclusive tries the body once more).
	tokenRefused atomic.Bool
	folders      func(added, changed, removed []model.FolderID)
	protections  *Protections
	// blocks is told the new mail of each sync (Config.Blocks).
	blocks *Blocks
	// reserved are the folder names at the top of the mailbox never listed.
	reserved []string

	mu      sync.Mutex
	account model.Account
	retired bool
	// watching is the event source's reader, running until stopWatch; changed is signalled on each
	// state change it tells (and when it opens: the state may have moved while it was closed).
	watching  bool
	stopWatch context.CancelFunc
	// watchDone closes when the reader watch started last has ended.
	watchDone chan struct{}
	changed   chan struct{}

	// heldRead, when set (by tests), is told how many held Emails each page of the folder read
	// holds.
	heldRead func(n int)
	// aheadWaits, when set (by tests), is told how many downloads fetching ahead has under way
	// each time it waits for one of them to come before it starts another.
	aheadWaits func(inFlight int)
}

// NewJMAPSyncer is a JMAP syncer for c.Account.
func NewJMAPSyncer(c Config) *JMAPSyncer {
	s := &JMAPSyncer{
		store: c.Store, accounts: c.Accounts, lock: c.Lock, now: c.Now, idleTimeout: c.IdleTimeout,
		journal: c.Journal, changes: c.Changes, held: c.Held, folders: c.FoldersChanged, protections: c.Protections,
		account: c.Account, changed: make(chan struct{}, 1), blocks: c.Blocks, reserved: c.Reserved, smtpWaits: c.smtpWaits,
		sendHold: ownSendHold(c.sendHold), log: c.log,
		beforeRows: c.beforeRows, windowSize: c.jmapWindow, indexPageSize: c.indexPage, watchRetry: c.jmapWatchRetry, watchRetryMax: c.jmapWatchRetryMax,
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
func (s *JMAPSyncer) Account() model.Account {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.account
}

// Update takes the same account with new settings that need no new syncer (a display name).
func (s *JMAPSyncer) Update(a model.Account) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if a.ID == s.account.ID {
		s.account = a
	}
}

// jmapClosed is the failure of a syncer retired under an operation.
func jmapClosed() error { return &SyncError{Kind: KindJMAP, Err: jmap.ErrTransport} }

func (s *JMAPSyncer) isRetired() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.retired
}

func (s *JMAPSyncer) isCurrent() bool { return !s.isRetired() }

// exclusive runs body in the account's turn, unless the syncer is retired. A body that met a
// session out of date (its API url gone) runs once more, on the session read again: only the
// session says whether JMAP is still offered.
func (s *JMAPSyncer) exclusive(ctx context.Context, body func(context.Context) error) error {
	ctx = model.WithMailbox(model.TurnOf(ctx), s.Account())
	if retry.IsPaced(ctx) {
		var err error
		if ctx, err = s.pace(ctx); err != nil {
			return err
		}
	}
	started := time.Now()
	if err := takeTurn(ctx, s.lock); err != nil {
		return &SyncError{Kind: KindCancelled, Err: err}
	}
	waited(ctx, started)
	defer s.lock.Release()
	if s.isRetired() {
		return jmapClosed()
	}
	s.tokenRefused.Store(false)
	err := body(ctx)
	switch {
	case ctx.Err() != nil:
	case errors.Is(err, jmap.ErrSessionStale):
		err = body(ctx)
	case errors.Is(err, jmap.ErrAuth) && s.tokenRefused.Swap(false):
		// A token refused is renewed once (its session let go, the token dropped), and the body
		// runs again on it; refused again, the sign-in is needed.
		err = body(ctx)
	}
	return err
}

// pace is Syncer.pace over JMAP: the place is waited for before the account's turn, and the turn's
// requests are unpaced. A session that cannot be had is met by the turn's own call.
func (s *JMAPSyncer) pace(ctx context.Context) (context.Context, error) {
	if c, err := s.accounts.JMAP(ctx, s.Account()); err == nil {
		if err := c.Pace(ctx); err != nil {
			return ctx, &SyncError{Kind: KindCancelled, Err: err}
		}
	}
	return retry.Unpaced(ctx), nil
}

// client is the account's JMAP session; one that offers no mail is refused.
func (s *JMAPSyncer) client(ctx context.Context) (*jmap.Client, error) {
	c, err := s.accounts.JMAP(ctx, s.Account())
	if err != nil {
		return nil, s.err(err)
	}
	if !c.Session().HasMail() {
		return nil, &SyncError{Kind: KindJMAP, Err: jmap.ErrNotFound}
	}
	return c, nil
}

// err is a JMAP call's error as a SyncError; a sign-in refused lets go of the session and of the
// token it signed in with, so the next call signs in again with the account's credential then (a
// token renewed).
func (s *JMAPSyncer) err(err error) error {
	if errors.Is(err, jmap.ErrAuth) && s.accounts.JMAPRefused(s.Account()) {
		s.tokenRefused.Store(true)
	}
	return jmapErr(err)
}

// tell passes a change on, when there is one and someone to tell.
func (s *JMAPSyncer) tell(c Change) {
	if s.changes != nil && !c.empty() {
		s.changes(c)
	}
}

// folder is one of the account's folders.
func (s *JMAPSyncer) folder(ctx context.Context, id model.FolderID) (model.Folder, error) {
	f, err := s.store.Folder(ctx, id)
	if err != nil {
		return model.Folder{}, storeErr(err)
	}
	if f.Account != s.Account().ID {
		return model.Folder{}, ErrNoSuchFolder
	}
	return f, nil
}

// MARK: folders

// jmapListed is a mailbox as the store keeps it: its path and kind.
type jmapListed struct {
	jmap.Mailbox
	path string
	kind model.FolderKind
}

// jmapFolders is the mailboxes to show: each with its path (its parents' names joined), those
// without a path (a parent missing, a loop) left out, a reserved one at the top and those under it
// left out, each path once.
func jmapFolders(boxes []jmap.Mailbox, reserved []string) []jmapListed {
	byID := map[string]jmap.Mailbox{}
	for _, b := range boxes {
		byID[b.ID] = b
	}
	paths := map[string]string{}
	var pathOf func(id string, depth int) (string, bool)
	pathOf = func(id string, depth int) (string, bool) {
		if p, ok := paths[id]; ok {
			return p, p != ""
		}
		b, ok := byID[id]
		if !ok || depth > maxJMAPFolderDepth {
			return "", false
		}
		paths[id] = "" // a loop comes back here and finds no path
		if b.ParentID == "" && isReserved(reserved, b.Name) {
			return "", false
		}
		path := graphSegment(b.Name)
		if b.ParentID != "" {
			parent, ok := pathOf(b.ParentID, depth+1)
			if !ok {
				return "", false
			}
			path = parent + jmapDelimiter + path
		}
		paths[id] = path
		return path, true
	}
	seen := map[string]bool{}
	kinds := map[model.FolderKind]bool{}
	var out []jmapListed
	for _, b := range boxes {
		if len(out) >= maxFolders {
			break
		}
		path, ok := pathOf(b.ID, 0)
		if !ok || seen[path] {
			continue
		}
		seen[path] = true
		kind, special := jmapKinds[b.Role]
		if !special || kinds[kind] {
			kind = model.FolderOther
		}
		kinds[kind] = kind != model.FolderOther
		out = append(out, jmapListed{Mailbox: b, path: path, kind: kind})
	}
	return out
}

// SyncFolders reads the account's mailboxes into the store. A folder held keeps its row (its id,
// favourite mark and mail) when the server has it under the same Mailbox id, renamed or moved as
// the server has it; a held folder without one (held from IMAP) is matched by its kind, else its
// path (sharedPath), and its mail matched to the Emails at its next sync. A held folder the server
// has not goes.
func (s *JMAPSyncer) SyncFolders(ctx context.Context) error {
	return s.exclusive(ctx, func(ctx context.Context) error {
		c, err := s.client(ctx)
		if err != nil {
			return err
		}
		boxes, _, err := c.Mailboxes(ctx)
		if err != nil {
			return s.err(err)
		}
		return s.refreshFolders(ctx, jmapFolders(boxes, s.reserved))
	})
}

// jmapMatch is a listed mailbox and the held folder it is, if any.
type jmapMatch struct {
	listed jmapListed
	held   model.Folder
	found  bool
}

func (s *JMAPSyncer) refreshFolders(ctx context.Context, listed []jmapListed) error {
	if !slices.ContainsFunc(listed, func(f jmapListed) bool { return f.kind == model.FolderInbox }) {
		return &SyncError{Kind: KindJMAP, Err: jmap.ErrMalformed}
	}
	a := s.Account()
	known, err := s.store.Folders(ctx, a.ID)
	if err != nil {
		return storeErr(err)
	}
	byJMAP := map[string]model.Folder{}
	jmapOf := map[model.FolderID]string{}
	for _, k := range known {
		id, _, ok, err := s.store.JMAPFolder(ctx, k.ID)
		if err != nil {
			return storeErr(err)
		}
		if ok {
			byJMAP[id], jmapOf[k.ID] = k, id
		}
	}
	matches := jmapMatchFolders(listed, known, byJMAP)
	moves := map[model.FolderID]string{}
	for _, m := range matches {
		if m.found && m.held.Path != m.listed.path {
			moves[m.held.ID] = m.listed.path
		}
	}
	retired, err := s.store.RepathFolders(ctx, a.ID, moves, jmapDelimiter)
	if err != nil {
		return storeErr(err)
	}
	for _, r := range retired {
		s.tell(Change{Folder: r.Folder, Removed: r.Removed, Threads: r.Threads})
		s.tell(Change{Folder: r.To, Removed: r.Replaced, Threads: r.ReplacedThreads, Added: r.Moved})
	}
	// A folder synced over IMAP before (held without a Mailbox id) keeps its mail: its next sync
	// matches each message held to its Email (byWindow), nothing fetched again that is held.
	byPath := map[string]model.Folder{}
	for _, f := range known {
		if _, ok := byPath[f.Path]; !ok {
			byPath[f.Path] = f
		}
	}
	folders := make([]model.Folder, 0, len(matches))
	for _, m := range matches {
		favorite := byPath[m.listed.path].IsFavorite
		if m.found {
			favorite = m.held.IsFavorite
		}
		folders = append(folders, model.Folder{
			Account: a.ID, Path: m.listed.path, Name: m.listed.Name, Kind: m.listed.kind,
			UIDValidity: jmapUIDValidity, IsFavorite: favorite, Delimiter: jmapDelimiter,
		})
	}
	pending, err := s.store.Pending(ctx, a.ID, maxPending)
	if err != nil {
		return storeErr(err)
	}
	queued := make([]model.Action, 0, len(pending))
	for _, p := range pending {
		queued = append(queued, p.Action)
	}
	if err := s.store.ReplaceFolders(ctx, a.ID, project(folders, known, queued)); err != nil {
		return storeErr(err)
	}
	after, err := s.store.Folders(ctx, a.ID)
	if err != nil {
		return storeErr(err)
	}
	idAt := map[string]model.FolderID{}
	for _, f := range after {
		idAt[f.Path] = f.ID
	}
	for _, m := range matches {
		id, ok := idAt[m.listed.path]
		if !ok || jmapOf[id] == m.listed.ID {
			continue
		}
		if err := s.store.SetJMAPFolder(ctx, id, m.listed.ID); err != nil {
			return storeErr(err)
		}
	}
	// Folders made here go where the server keeps them: a mailbox has no namespace prefix.
	if held, ok, err := s.store.AccountSetting(ctx, a.ID, store.SettingFolderPrefix); err != nil {
		return storeErr(err)
	} else if !ok || held != `""` {
		if err := s.store.SetAccountSetting(ctx, a.ID, store.SettingFolderPrefix, `""`); err != nil {
			return storeErr(err)
		}
	}
	tellFolderChanges(ctx, s.store, a.ID, known, s.folders)
	return nil
}

// jmapMatchFolders pairs each listed mailbox with the held folder it is: by Mailbox id, else (a
// folder held without one) by kind for a special folder and by path for any other. A held folder
// is matched once.
func jmapMatchFolders(listed []jmapListed, known []model.Folder, byJMAP map[string]model.Folder) []jmapMatch {
	out := make([]jmapMatch, len(listed))
	taken := map[model.FolderID]bool{}
	for _, held := range byJMAP {
		taken[held.ID] = true
	}
	for i, f := range listed {
		out[i].listed = f
		if held, ok := byJMAP[f.ID]; ok {
			out[i].held, out[i].found = held, true
		}
	}
	pick := func(i int, fits func(model.Folder) bool) {
		for _, k := range known {
			if !taken[k.ID] && fits(k) {
				out[i].held, out[i].found = k, true
				taken[k.ID] = true
				return
			}
		}
	}
	// Special folders first, so a plain folder never takes a held special one by its path.
	for i, f := range listed {
		if !out[i].found && f.kind != model.FolderOther {
			pick(i, func(k model.Folder) bool { return k.Kind == f.kind })
		}
	}
	for i, f := range listed {
		if !out[i].found && f.kind == model.FolderOther {
			pick(i, func(k model.Folder) bool { return sharedPath(k.Path, k.Delimiter) == sharedPath(f.path, jmapDelimiter) })
		}
	}
	return out
}

// Inbox is the account's Inbox, its folders read first when the store has none.
func (s *JMAPSyncer) Inbox(ctx context.Context) (model.Folder, error) {
	if f, ok, err := heldInbox(ctx, s.store, s.Account().ID); err != nil || ok {
		return f, err
	}
	if err := s.SyncFolders(ctx); err != nil {
		return model.Folder{}, err
	}
	if f, ok, err := heldInbox(ctx, s.store, s.Account().ID); err != nil || ok {
		return f, err
	}
	return model.Folder{}, ErrNoSuchFolder
}

// MessagesUnder is how many messages the folder at path and those under it hold here.
func (s *JMAPSyncer) MessagesUnder(ctx context.Context, path, delimiter string) (int, error) {
	folders, err := s.store.Folders(ctx, s.Account().ID)
	if err != nil {
		return 0, storeErr(err)
	}
	var ids []model.FolderID
	for _, f := range folders {
		if f.Path == path || (delimiter != "" && strings.HasPrefix(f.Path, path+delimiter)) {
			ids = append(ids, f.ID)
		}
	}
	n, err := s.store.HeldIn(ctx, ids)
	return n, storeErr(err)
}

// MARK: a folder's mail

// SyncFolder sends the queued changes first (the server's state then holds them), then brings the
// folder in step: by Email/changes since the state it was last in step at, or, with none (or one
// the server can no longer tell from), by asking for its window again. What the queue's run
// reports (RunActions) is returned once the folder is synced.
func (s *JMAPSyncer) SyncFolder(ctx context.Context, folder model.FolderID) error {
	var refusal error
	if err := s.exclusive(ctx, func(ctx context.Context) error {
		var err error
		refusal, err = s.runQueue(ctx)
		return err
	}); err != nil {
		return err
	}
	if err := s.exclusive(ctx, func(ctx context.Context) error { return s.bringIn(ctx, folder) }); err != nil {
		return err
	}
	if err := s.matchRest(ctx, folder); err != nil {
		return err
	}
	return refusal
}

// maxMatchTurns bounds the rounds of a folder's match one sync goes on with after its own: a
// round of maxJMAPWindow each, so a folder of 64 rounds (320,000 messages) is matched within one
// sync; the rest waits for the next.
const maxMatchTurns = 64

// matchRest matches the rounds of the folder's mail held from IMAP left after a sync's, each in a
// turn of its own (the owner's work, the queue and the other syncs go between them), until none is
// left, a round matched nothing more, or maxMatchTurns: a large folder is matched whole soon after
// the move, not a round a poll.
func (s *JMAPSyncer) matchRest(ctx context.Context, folder model.FolderID) error {
	left, err := s.unmatched(ctx, folder)
	if err != nil {
		return err
	}
	for turn := 0; len(left) > 0 && turn < maxMatchTurns && ctx.Err() == nil; turn++ {
		if err := s.exclusive(ctx, func(ctx context.Context) error { return s.bringIn(ctx, folder) }); err != nil {
			return err
		}
		now, err := s.unmatched(ctx, folder)
		if err != nil {
			return err
		}
		if slices.Equal(now, left) {
			// The round matched nothing more (a span read cut): the next sync goes on.
			return nil
		}
		left = now
	}
	return nil
}

// unmatched is the ids of the folder's newest round of mail held from IMAP not matched yet.
func (s *JMAPSyncer) unmatched(ctx context.Context, folder model.FolderID) ([]model.MessageID, error) {
	round, err := s.store.MoveCandidates(ctx, folder, s.window())
	if err != nil {
		return nil, storeErr(err)
	}
	ids := make([]model.MessageID, 0, len(round))
	for _, u := range round {
		ids = append(ids, u.ID)
	}
	return ids, nil
}

// bringIn brings the folder in step with its Mailbox.
func (s *JMAPSyncer) bringIn(ctx context.Context, id model.FolderID) error {
	folder, err := s.folder(ctx, id)
	if err != nil {
		return err
	}
	box, state, ok, err := s.store.JMAPFolder(ctx, id)
	if err != nil {
		return storeErr(err)
	}
	if !ok {
		// A folder made here the server does not have yet: nothing to sync.
		return nil
	}
	c, err := s.client(ctx)
	if err != nil {
		return err
	}
	// Messages held from IMAP not matched to their Emails yet (the account moved, a folder larger
	// than a round): the window again, the next round of them matched.
	unmatched, err := s.store.MoveCandidates(ctx, id, 1)
	if err != nil {
		return storeErr(err)
	}
	if state != "" && len(unmatched) == 0 {
		err := s.byChanges(ctx, c, folder, box, state)
		if !errors.Is(err, jmap.ErrCannotCalculate) {
			return err
		}
	}
	return s.byWindow(ctx, c, folder, box)
}

// byChanges takes what changed since state, a round of at most maxJMAPChanges ids at a time, each
// round's state kept as it is reached. ErrCannotCalculate (the adapter's) when the server cannot
// tell from state.
func (s *JMAPSyncer) byChanges(ctx context.Context, c *jmap.Client, folder model.Folder, box, state string) error {
	for range maxChangeRounds {
		ch, err := c.EmailChanges(ctx, state, maxJMAPChanges)
		if errors.Is(err, jmap.ErrCannotCalculate) {
			return err
		}
		if err != nil {
			return s.err(err)
		}
		if err := s.takeChanges(ctx, c, folder, box, ch); err != nil {
			return err
		}
		if err := s.store.SetJMAPState(context.WithoutCancel(ctx), folder.ID, ch.NewState); err != nil {
			return storeErr(err)
		}
		if !ch.More || ch.NewState == state {
			return nil
		}
		state = ch.NewState
	}
	return nil
}

// takeChanges applies a round of changes to the folder: an Email gone, or no longer in its
// Mailbox, leaves it; one now in it is brought in; one held has its keywords as the server has
// them.
func (s *JMAPSyncer) takeChanges(ctx context.Context, c *jmap.Client, folder model.Folder, box string, ch jmap.Changes) error {
	// Only the Emails the round names are looked up.
	held, err := s.store.JMAPMessages(ctx, folder.ID, slices.Concat(ch.Destroyed, ch.Created, ch.Updated))
	if err != nil {
		return storeErr(err)
	}
	var gone []model.MessageID
	for _, id := range ch.Destroyed {
		if m, ok := held[id]; ok {
			gone = append(gone, m)
		}
	}
	ask := slices.Concat(ch.Created, ch.Updated)
	if len(ask) > 0 {
		states, missing, _, err := c.Emails(ctx, ask, jmap.GetOptions{Properties: jmap.PropertiesState})
		if err != nil {
			return s.err(err)
		}
		for _, id := range missing {
			if m, ok := held[id]; ok {
				gone = append(gone, m)
			}
		}
		more, out, err := s.applyStates(ctx, folder, box, held, states)
		if err != nil {
			return err
		}
		gone = append(gone, out...)
		if err := s.storeHeldSpan(ctx, c, folder, more); err != nil {
			return err
		}
	}
	return s.removeIDs(ctx, folder.ID, gone)
}

// storeHeldSpan brings in, as storeNew by a sync, the Emails of ids received within what the folder
// holds: its window, or as far back as Older brought it (held_since). An older one (its keywords
// changed by another app, or moved in) is left for Older, as a sync of the window leaves it.
func (s *JMAPSyncer) storeHeldSpan(ctx context.Context, c *jmap.Client, folder model.Folder, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	emails, _, _, err := c.Emails(ctx, dedupe(ids), jmap.GetOptions{Properties: jmap.PropertiesRow})
	if err != nil {
		return s.err(err)
	}
	since, err := s.store.HeldSince(ctx, folder.ID)
	if err != nil {
		return storeErr(err)
	}
	if since.IsZero() {
		// Nothing older brought in: the window is what the folder holds.
		since = s.now().Add(-syncWindow(ctx, s.store, folder.Account))
	}
	kept := emails[:0]
	for _, e := range emails {
		if since.Equal(allHeld) || e.ReceivedAt.IsZero() || !e.ReceivedAt.Before(since) {
			kept = append(kept, e)
		}
	}
	_, err = s.storeEmails(ctx, c, folder, nil, kept, true)
	return err
}

// applyStates sets the keywords of held emails still in the Mailbox as the server has them, and
// answers the ids in it not held (to bring in) and the held rows no longer in it (to remove).
func (s *JMAPSyncer) applyStates(ctx context.Context, folder model.Folder, box string, held map[string]model.MessageID,
	states []jmap.Email) (fresh []string, gone []model.MessageID, err error) {
	var changed, both []model.MessageID
	for _, e := range states {
		if m, isHeld := held[e.ID]; isHeld && slices.Contains(e.MailboxIDs, box) {
			both = append(both, m)
		}
	}
	// What each held one holds now, in one read, and what changed of it in one write.
	rows, err := s.store.FlagsOf(ctx, both)
	if err != nil {
		return nil, nil, storeErr(err)
	}
	writes := map[model.MessageID]store.FlagWrite{}
	keywords := map[uint32][]string{}
	for _, e := range states {
		m, isHeld := held[e.ID]
		in := slices.Contains(e.MailboxIDs, box)
		switch {
		case in && !isHeld:
			fresh = append(fresh, e.ID)
		case !in && isHeld:
			gone = append(gone, m)
		case in && isHeld:
			row, ok := rows[m]
			if !ok {
				continue // gone meanwhile
			}
			flags := imapFlags(e.Keywords)
			to := store.HeldFlags{Read: hasKeyword(flags, `\Seen`), Flagged: hasKeyword(flags, `\Flagged`),
				Phishing: hasKeyword(flags, phishingKeyword)}
			if _, twice := writes[m]; !twice && (row.Read != to.Read || row.Flagged != to.Flagged || row.Phishing != to.Phishing) {
				writes[m] = store.FlagWrite{Was: row, To: to}
				changed = append(changed, m)
			}
			if row.UID > 0 {
				keywords[row.UID] = flags
			}
		}
	}
	if err := s.store.SetHeldFlags(ctx, writes); err != nil {
		return nil, nil, storeErr(err)
	}
	if len(keywords) > 0 {
		if err := s.store.SetKeywords(ctx, folder.ID, keywords); err != nil {
			return nil, nil, storeErr(err)
		}
	}
	s.tell(Change{Folder: folder.ID, Changed: changed})
	return fresh, gone, nil
}

// imapFlags is JMAP's keywords as IMAP's flags (RFC 8621 §4.1.1): $seen, $flagged, $answered and
// $draft its system flags, every other keyword as it is.
func imapFlags(keywords []string) []string {
	system := map[string]string{"$seen": `\Seen`, "$flagged": `\Flagged`, "$answered": `\Answered`, "$draft": `\Draft`}
	out := make([]string, 0, len(keywords))
	for _, k := range keywords {
		if f, ok := system[strings.ToLower(k)]; ok {
			out = append(out, f)
		} else {
			out = append(out, k)
		}
	}
	return out
}

// byWindow asks for the folder's window again, newest first, from a state taken before it: what
// the server has in it and the folder does not hold is brought in, what the folder holds is
// asked for by id (its keywords taken, a row whose Email is gone or left the Mailbox removed). A
// held body stays: a row is matched by its Email id. Messages held from IMAP (the account moved)
// are matched a round at a time (matchRound).
func (s *JMAPSyncer) byWindow(ctx context.Context, c *jmap.Client, folder model.Folder, box string) error {
	after := s.now().Add(-syncWindow(ctx, s.store, folder.Account))
	ids, state, cut, err := c.QueryWindow(ctx, jmap.Query{InMailboxes: []string{box}, After: after}, s.window())
	if err != nil {
		return s.err(err)
	}
	// What is held is asked for a page at a time: its keywords taken, a row whose Email is gone or
	// left the Mailbox removed.
	err = s.heldPages(ctx, folder.ID, func(held map[string]model.MessageID) error {
		heldIDs := slices.Sorted(maps.Keys(held))
		states, missing, _, err := c.Emails(ctx, heldIDs, jmap.GetOptions{Properties: jmap.PropertiesState})
		if err != nil {
			return s.err(err)
		}
		var gone []model.MessageID
		for _, id := range missing {
			gone = append(gone, held[id])
		}
		_, out, err := s.applyStates(ctx, folder, box, held, states)
		if err != nil {
			return err
		}
		return s.removeIDs(ctx, folder.ID, append(gone, out...))
	})
	if err != nil {
		return err
	}
	fresh, err := s.notHeld(ctx, folder.ID, ids)
	if err != nil {
		return err
	}
	round, err := s.store.MoveCandidates(ctx, folder.ID, s.window()+1)
	if err != nil {
		return storeErr(err)
	}
	if len(round) == 0 {
		if err := s.storeNew(ctx, c, folder, fresh, true); err != nil {
			return err
		}
	} else {
		left, err := s.matchRound(ctx, c, folder, box, round, fresh)
		if err != nil {
			return err
		}
		if err := s.removeIDs(ctx, folder.ID, left); err != nil {
			return err
		}
	}
	if cut {
		// The window was cut short of its start: what is held reaches back to its oldest Email, and
		// Older goes on from there.
		if err := s.heldSinceCut(ctx, c, folder.ID, ids[len(ids)-1]); err != nil {
			return err
		}
	}
	return storeErr(s.store.SetJMAPState(context.WithoutCancel(ctx), folder.ID, state))
}

// heldSinceCut keeps that the folder's mail is held back to the Email of id, the oldest of a
// window cut short: older mail is Older's to bring in.
func (s *JMAPSyncer) heldSinceCut(ctx context.Context, c *jmap.Client, folder model.FolderID, id string) error {
	got, _, _, err := c.Emails(ctx, []string{id}, jmap.GetOptions{Properties: []string{"id", "receivedAt"}})
	if err != nil {
		return s.err(err)
	}
	if len(got) == 0 || got[0].ReceivedAt.IsZero() {
		return nil
	}
	return storeErr(s.store.SetHeldSince(ctx, folder, got[0].ReceivedAt))
}

// notHeld is those of ids the folder does not hold, looked up by their ids.
func (s *JMAPSyncer) notHeld(ctx context.Context, folder model.FolderID, ids []string) ([]string, error) {
	held, err := s.store.JMAPMessages(ctx, folder, ids)
	if err != nil {
		return nil, storeErr(err)
	}
	var out []string
	for _, id := range ids {
		if _, ok := held[id]; !ok {
			out = append(out, id)
		}
	}
	return out, nil
}

// heldPages hands each, a page at a time (indexPage, lowest Email id first), the messages the folder
// holds under an Email id. Each page starts past the last one's highest id, so what each removes
// does not move the next.
func (s *JMAPSyncer) heldPages(ctx context.Context, folder model.FolderID, each func(map[string]model.MessageID) error) error {
	after := ""
	for {
		page, err := s.store.JMAPHeldPage(ctx, folder, after, s.indexPageRows())
		if err != nil {
			return storeErr(err)
		}
		if s.heldRead != nil {
			s.heldRead(len(page))
		}
		if len(page) == 0 {
			return nil
		}
		if err := each(page); err != nil {
			return err
		}
		if len(page) < s.indexPageRows() {
			return nil
		}
		after = slices.Max(slices.Collect(maps.Keys(page)))
	}
}

// matchRound matches a round of messages held from IMAP (at most maxJMAPWindow, newest first) to
// the Emails of the folder's Mailbox received between the round's oldest and newest (moveDateSlack
// wider, the two protocols' dates apart), page by page, with the window's fresh ids: those not
// matched are brought in as new. It answers the round's messages in the folder that no Email is,
// which the server no longer has. A folder larger than a round is matched round after round, each
// in a turn of its own within the same sync (matchRest; bringIn goes by the window while any is
// left).
func (s *JMAPSyncer) matchRound(ctx context.Context, c *jmap.Client, folder model.Folder, box string,
	round []store.MoveCandidate, fresh []string) ([]model.MessageID, error) {
	// round holds one more than a round when more are left: an Email received before the next
	// round's newest (and moveDateSlack) may be one of the next round's, and is left for it.
	var leaveBefore time.Time
	if len(round) > s.window() {
		if next := round[s.window()].Date; !next.IsZero() {
			leaveBefore = next.Add(moveDateSlack)
		}
		round = round[:s.window()]
	}
	return s.matchSpan(ctx, c, folder, box, round, fresh, leaveBefore)
}

// dateSpan is the oldest and newest date among the messages (zero for none dated).
func dateSpan(round []store.MoveCandidate) (oldest, newest time.Time) {
	for _, u := range round {
		if u.Date.IsZero() {
			continue
		}
		if oldest.IsZero() || u.Date.Before(oldest) {
			oldest = u.Date
		}
		if newest.IsZero() || u.Date.After(newest) {
			newest = u.Date
		}
	}
	return oldest, newest
}

// matchSpan is matchRound's work for round (newest first), Emails received before leaveBefore left
// for later. When the span's Emails are more than a read takes (four rounds' worth, cut), nothing
// of the round is taken for gone from that read: the round is halved, the newer half matched first
// (leaving the Emails the older half's span may hold to it) and then the older, each narrower, so
// a round whose messages lie far apart (an old one among recent ones) still resolves instead of
// being cut again at every sync. A single message's span (two days) cut still leaves it for the
// next sync.
func (s *JMAPSyncer) matchSpan(ctx context.Context, c *jmap.Client, folder model.Folder, box string,
	round []store.MoveCandidate, fresh []string, leaveBefore time.Time) ([]model.MessageID, error) {
	oldest, newest := dateSpan(round)
	q := jmap.Query{InMailboxes: []string{box}}
	if !oldest.IsZero() {
		q.After, q.Before = oldest.Add(-moveDateSlack), newest.Add(moveDateSlack)
	}
	// The span's Emails: as many as the round may match, four times over before it is cut.
	spanned, _, cut, err := c.QueryWindow(ctx, q, 4*s.window())
	if err != nil {
		return nil, s.err(err)
	}
	if cut && len(round) > 1 {
		half := len(round) / 2
		newer, older := round[:half], round[half:]
		leaveNewer := leaveBefore
		if _, olderNewest := dateSpan(older); !olderNewest.IsZero() && olderNewest.Add(moveDateSlack).After(leaveNewer) {
			leaveNewer = olderNewest.Add(moveDateSlack)
		}
		gone, err := s.matchSpan(ctx, c, folder, box, newer, fresh, leaveNewer)
		if err != nil {
			return nil, err
		}
		// What the newer half brought in is held now: the older half matches the rest.
		rest, err := s.notHeld(ctx, folder.ID, fresh)
		if err != nil {
			return nil, err
		}
		more, err := s.matchSpan(ctx, c, folder, box, older, rest, leaveBefore)
		return append(gone, more...), err
	}
	outside, err := s.notHeld(ctx, folder.ID, spanned)
	if err != nil {
		return nil, err
	}
	ids := dedupe(append(slices.Clone(fresh), outside...))
	left, err := s.matchMoved(ctx, c, folder, box, round, ids, leaveBefore)
	if err != nil || cut {
		return nil, err
	}
	var gone []model.MessageID
	for _, u := range left {
		switch {
		case u.Folder == folder.ID:
			gone = append(gone, u.ID)
		case u.UID == 0 && u.OnServer:
			// A row waiting elsewhere for a change queued from this folder (a move) whose message
			// the server no longer has here: gone from its source, the change is done with, as
			// over IMAP, and the row goes (the change then finds nothing, and is done). A row that
			// was never on the server (a draft not saved there) exists only here: it stays.
			if err := s.host().settleMove(ctx, u.ID, u.Folder, 0); err != nil {
				return nil, err
			}
		}
	}
	return gone, nil
}

// matchMoved brings in the Emails of ids new to the folder, a batch at a time (matchBatch), each
// matched to a message held from IMAP where one is it (matchEmails: among unmatched, and among every
// message of the folder's match by the id across folders): that row is kept as it is, with its id,
// body, opened mark and invitation state, and takes the Email's id and keywords (unless a change of
// it waits for the server); every other Email is stored as new, but one received before
// leaveBefore (a later round's to match). It answers the messages of unmatched that matched none.
func (s *JMAPSyncer) matchMoved(ctx context.Context, c *jmap.Client, folder model.Folder, box string,
	unmatched []store.MoveCandidate, ids []string, leaveBefore time.Time) ([]store.MoveCandidate, error) {
	ids = dedupe(ids)
	for start := 0; start < len(ids); start += matchBatch {
		emails, _, _, err := c.Emails(ctx, ids[start:min(start+matchBatch, len(ids))], jmap.GetOptions{Properties: jmap.PropertiesRow})
		if err != nil {
			return nil, s.err(err)
		}
		emailIDs := make([]string, 0, len(emails))
		for _, e := range emails {
			emailIDs = append(emailIDs, e.ID)
		}
		byID, err := s.store.MoveCandidatesByEmailID(ctx, folder.ID, emailIDs)
		if err != nil {
			return nil, storeErr(err)
		}
		among := slices.Clone(unmatched)
		for _, b := range byID {
			if !slices.ContainsFunc(among, func(u store.MoveCandidate) bool { return u.ID == b.ID }) {
				among = append(among, b)
			}
		}
		pairs := matchEmails(among, emails)
		var rest []jmap.Email
		matched := map[model.MessageID]bool{}
		for _, e := range emails {
			u, ok := pairs[e.ID]
			if !ok {
				rest = append(rest, e)
				continue
			}
			if err := s.store.MatchJMAPMessage(ctx, u.ID, folder.ID, e.ID, e.BlobID, e.Size); err != nil {
				if errors.Is(err, store.ErrNoSuchMessage) {
					continue // gone meanwhile
				}
				return nil, storeErr(err)
			}
			matched[u.ID] = true
			waits, err := s.store.WaitsForServer(ctx, u.ID)
			if err != nil {
				return nil, storeErr(err)
			}
			if u.Folder != folder.ID || waits {
				continue
			}
			if _, _, err := s.applyStates(ctx, folder, box, map[string]model.MessageID{e.ID: u.ID}, []jmap.Email{e}); err != nil {
				return nil, err
			}
		}
		if !leaveBefore.IsZero() {
			rest = slices.DeleteFunc(rest, func(e jmap.Email) bool { return e.ReceivedAt.Before(leaveBefore) })
		}
		if _, err := s.storeEmails(ctx, c, folder, nil, rest, true); err != nil {
			return nil, err
		}
		unmatched = slices.DeleteFunc(slices.Clone(unmatched), func(u store.MoveCandidate) bool { return matched[u.ID] })
	}
	return unmatched, nil
}

// matchBatch is how many Emails are asked for and matched at a time: a batch's rows are held in
// memory together, the folder's whole span never.
const matchBatch = 500

// moveDateSlack is how far the dates the two protocols give a message (IMAP's INTERNALDATE, JMAP's
// receivedAt) may be apart for the two to be one message matched by its Message-ID: a server may
// keep the two apart by a time zone.
const moveDateSlack = 24 * time.Hour

// serverMail is a message as the protocol moved to lists it, for the match: its key there (an
// Email id, a uid), the id the server gives the mail across folders, its Message-ID, size and date.
type serverMail struct {
	key, emailID, messageID string
	size                    int
	date                    time.Time
}

// matchEmails is matchHeld of Emails, by Email id.
func matchEmails(held []store.MoveCandidate, emails []jmap.Email) map[string]store.MoveCandidate {
	found := make([]serverMail, 0, len(emails))
	for _, e := range emails {
		found = append(found, serverMail{key: e.ID, emailID: e.ID, messageID: headerValue(e.Headers, "Message-ID"),
			size: e.Size, date: e.ReceivedAt})
	}
	return matchHeld(held, found)
}

// matchHeld pairs messages the server lists with messages held from the other protocol, each once:
// by the id the server gives the mail across folders where both have one and they are equal
// (RFC 8474 recommends a server give its EMAILID as the JMAP Email id), else by the Message-ID with
// the size (where both are known) and the date nearest within moveDateSlack. The pairs by key.
func matchHeld(held []store.MoveCandidate, found []serverMail) map[string]store.MoveCandidate {
	out := map[string]store.MoveCandidate{}
	taken := map[model.MessageID]bool{}
	byEmailID := map[string]store.MoveCandidate{}
	byMessageID := map[string][]store.MoveCandidate{}
	for _, h := range held {
		if id := bareEmailID(h.EmailID); id != "" {
			byEmailID[id] = h
		}
		if mid := bareMessageID(h.MessageIDHeader); mid != "" {
			byMessageID[mid] = append(byMessageID[mid], h)
		}
	}
	for _, f := range found {
		if h, ok := byEmailID[bareEmailID(f.emailID)]; ok && bareEmailID(f.emailID) != "" && !taken[h.ID] {
			out[f.key], taken[h.ID] = h, true
		}
	}
	for _, f := range found {
		if _, ok := out[f.key]; ok {
			continue
		}
		mid := bareMessageID(f.messageID)
		if mid == "" {
			continue
		}
		best, found := store.MoveCandidate{}, false
		for _, h := range byMessageID[mid] {
			if taken[h.ID] || h.Size > 0 && f.size > 0 && h.Size != f.size {
				continue
			}
			off := h.Date.Sub(f.date).Abs()
			if off > moveDateSlack {
				continue
			}
			if !found || off < best.Date.Sub(f.date).Abs() {
				best, found = h, true
			}
		}
		if found {
			out[f.key], taken[best.ID] = best, true
		}
	}
	return out
}

// bareEmailID is a server's id of a mail across folders as both protocols give it: IMAP's EMAILID
// without the "oid:" the store keeps it under; "" for none, and for Gmail's ("gm:"), which JMAP
// never gives.
func bareEmailID(id string) string {
	if strings.HasPrefix(id, "gm:") {
		return ""
	}
	return strings.TrimPrefix(id, "oid:")
}

// headerValue is the first value of the header field named, "" for none.
func headerValue(headers []jmap.Header, name string) string {
	for _, h := range headers {
		if strings.EqualFold(h.Name, name) {
			return h.Value
		}
	}
	return ""
}

// bareMessageID is a Message-ID without its angle brackets and the space around it.
func bareMessageID(v string) string {
	v = strings.TrimSpace(v)
	v = strings.TrimPrefix(v, "<")
	v = strings.TrimSuffix(v, ">")
	return strings.TrimSpace(v)
}

// storeNew asks for the emails of ids (each once) and stores them in the folder as rows, numbered
// here, and tells them added (synced: by a sync of the folder).
func (s *JMAPSyncer) storeNew(ctx context.Context, c *jmap.Client, folder model.Folder, ids []string, synced bool) error {
	_, err := s.storeEmails(ctx, c, folder, ids, nil, synced)
	return err
}

// storeEmails stores emails in the folder (those given, else those of ids asked for), each not
// held there, as rows numbered here; it answers their ids.
func (s *JMAPSyncer) storeEmails(ctx context.Context, c *jmap.Client, folder model.Folder, ids []string, emails []jmap.Email,
	synced bool) ([]model.MessageID, error) {
	if len(ids) > 0 && emails == nil {
		got, _, _, err := c.Emails(ctx, dedupe(ids), jmap.GetOptions{Properties: jmap.PropertiesRow})
		if err != nil {
			return nil, s.err(err)
		}
		emails = got
	}
	if len(emails) == 0 {
		return nil, nil
	}
	b, err := buildRows(ctx, s.store, s.Account(), folder)
	if err != nil {
		return nil, err
	}
	// Which are held already in one read, and the uids of the rest in one write.
	asked := make([]string, 0, len(emails))
	for _, e := range emails {
		asked = append(asked, e.ID)
	}
	held, err := s.store.JMAPMessages(ctx, folder.ID, asked)
	if err != nil {
		return nil, storeErr(err)
	}
	var fresh []jmap.Email
	seen := map[string]bool{}
	for _, e := range emails {
		if _, ok := held[e.ID]; !ok && !seen[e.ID] {
			seen[e.ID] = true
			fresh = append(fresh, e)
		}
	}
	if len(fresh) == 0 {
		return nil, nil
	}
	first, err := s.store.NextJMAPUIDs(ctx, folder.ID, len(fresh))
	if err != nil {
		return nil, storeErr(err)
	}
	if hook := s.beforeRows; hook != nil {
		hook(s.Account())
	}
	rows := make([]store.JMAPRow, 0, len(fresh))
	var attachments [][]store.Attachment
	for i, e := range fresh {
		uid := first + uint32(i) // the run holds len(fresh)
		flags := imapFlags(e.Keywords)
		list := jmapAttachments(e.Attachments)
		row := b.row(ctx, summary{UID: uid, IsRead: hasKeyword(flags, `\Seen`), IsFlagged: hasKeyword(flags, `\Flagged`),
			IsPhishing: hasKeyword(flags, phishingKeyword), Date: e.ReceivedAt, Headers: headerBlock(e.Headers),
			Preview: e.Preview, HasPreview: true, Structured: true, HasFile: hasFile(list), EmailID: e.ID, Size: e.Size,
			Keywords: flags})
		rows = append(rows, store.JMAPRow{Row: row, JMAPID: e.ID, BlobID: e.BlobID})
		attachments = append(attachments, list)
	}
	marked := make([]*model.MessageRow, len(rows))
	for i := range rows {
		marked[i] = &rows[i].Row
	}
	markAwaiting(ctx, s.store, folder, s.now(), marked)
	stored, err := s.store.UpsertJMAPMessages(ctx, folder.ID, rows)
	if err != nil {
		return nil, storeErr(err)
	}
	keywords := map[uint32][]string{}
	lists := map[model.MessageID][]store.Attachment{}
	for i, id := range stored {
		if i >= len(rows) {
			break
		}
		if len(rows[i].Row.Keywords) > 0 {
			keywords[rows[i].Row.UID] = rows[i].Row.Keywords
		}
		if len(attachments[i]) > 0 {
			lists[id] = attachments[i]
		}
	}
	if err := s.store.SetAttachmentLists(ctx, lists); err != nil {
		return nil, storeErr(err)
	}
	if len(keywords) > 0 {
		if err := s.store.SetKeywords(ctx, folder.ID, keywords); err != nil {
			return nil, storeErr(err)
		}
	}
	told := stored
	if synced {
		// A blocked sender's mail is moved before the rows are told: nothing announces it.
		plain := make([]model.MessageRow, 0, len(rows))
		received := make([]time.Time, 0, len(rows))
		for i, r := range rows {
			plain = append(plain, r.Row)
			received = append(received, fresh[i].ReceivedAt)
		}
		told = s.blocks.sortStored(ctx, folder, stored, plain, received)
	}
	s.tell(Change{Folder: folder.ID, Added: told, Synced: synced})
	return stored, nil
}

func dedupe(ids []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

// headerBlock is an email's header fields as a header block, each "Name:value" line as the
// server gave it in Raw form, folded lines kept; a CR or LF that folds no line, and NUL, taken
// out.
func headerBlock(headers []jmap.Header) []byte {
	var b strings.Builder
	for _, h := range headers {
		b.WriteString(h.Name)
		b.WriteByte(':')
		value := foldedSafe(h.Value)
		if value != "" && value[0] != ' ' && value[0] != '\t' {
			b.WriteByte(' ')
		}
		b.WriteString(value)
		b.WriteString("\r\n")
	}
	return []byte(b.String())
}

// foldedSafe is a Raw header value with its folds (CRLF before a space or a tab) kept and every
// other CR, LF and NUL taken out.
func foldedSafe(v string) string {
	var b strings.Builder
	for i := 0; i < len(v); i++ {
		c := v[i]
		switch {
		case c == 0:
		case c == '\r' && i+2 < len(v) && v[i+1] == '\n' && (v[i+2] == ' ' || v[i+2] == '\t'):
			b.WriteString("\r\n")
			i++
		case c == '\n' && i+1 < len(v) && (v[i+1] == ' ' || v[i+1] == '\t'):
			b.WriteString("\r\n")
		case c == '\r' || c == '\n':
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}

// jmapAttachments is an email's attachments as the store lists them, each by its part id.
func jmapAttachments(parts []jmap.BodyPart) []store.Attachment {
	var out []store.Attachment
	for _, p := range parts {
		out = append(out, store.Attachment{Section: p.PartID, Type: p.Type, Name: p.Name, Size: p.Size,
			Inline: p.Disposition == "inline"})
	}
	return out
}

// hasFile is whether a list holds a file: an attachment not shown inline.
func hasFile(list []store.Attachment) bool {
	return slices.ContainsFunc(list, func(a store.Attachment) bool { return !a.Inline })
}

// removeIDs removes the folder's rows, and tells it.
func (s *JMAPSyncer) removeIDs(ctx context.Context, folder model.FolderID, gone []model.MessageID) error {
	gone = slices.Compact(slices.Sorted(slices.Values(gone)))
	if len(gone) == 0 {
		return nil
	}
	// Every one in one write, the threads they leave read in it first.
	threads, err := s.store.RemoveGroups(ctx, [][]model.MessageID{gone})
	if err != nil || len(threads) == 0 {
		return storeErr(err)
	}
	s.tell(Change{Folder: folder, Removed: gone, Threads: threads[0]})
	return nil
}

// Older brings in the folder's mail from before what is held, newest first, at least atLeast
// messages (at most maxOlderBatch); whether older mail is left on the server.
func (s *JMAPSyncer) Older(ctx context.Context, id model.FolderID, atLeast int) (bool, error) {
	var more bool
	err := s.exclusive(ctx, func(ctx context.Context) error {
		folder, err := s.folder(ctx, id)
		if err != nil {
			return err
		}
		box, _, ok, err := s.store.JMAPFolder(ctx, id)
		if err != nil || !ok {
			return storeErr(err)
		}
		end, err := s.store.HeldSince(ctx, id)
		if err != nil {
			return storeErr(err)
		}
		if end.Equal(allHeld) {
			return nil
		}
		if end.IsZero() {
			end = s.now().Add(-syncWindow(ctx, s.store, folder.Account))
		}
		c, err := s.client(ctx)
		if err != nil {
			return err
		}
		n := min(max(1, atLeast), maxOlderBatch)
		// The bound is inclusive: mail received in the same second as the oldest held (where a
		// window was cut, or the last batch ended) is asked for too, and what of it is held is
		// skipped (storeEmails). A page of only held mail goes on to the next page of the same
		// query, so a second holding more than a page still comes in.
		before := end.Add(time.Second)
		position := 0
		for page := 0; ; page++ {
			// The server may answer fewer than asked (its own limit): what is left is told by its
			// answer.
			found, left, err := c.QueryEmails(ctx, jmap.Query{InMailboxes: []string{box}, Before: before, Limit: n,
				Position: position}, jmap.GetOptions{Properties: jmap.PropertiesRow})
			if err != nil {
				return s.err(err)
			}
			found = found[:min(len(found), n)]
			stored, err := s.storeEmails(ctx, c, folder, nil, found, false)
			if err != nil {
				return err
			}
			if !left || len(found) == 0 {
				more = false
				return storeErr(s.store.SetHeldSince(ctx, id, allHeld))
			}
			more = true
			oldest := found[len(found)-1].ReceivedAt
			if len(stored) > 0 || oldest.Before(end) || page >= maxOlderPages {
				return storeErr(s.store.SetHeldSince(ctx, id, oldest))
			}
			position += len(found)
		}
	})
	return more, err
}

// maxOlderPages bounds the pages of mail held already one look for older mail goes through before
// it brings in something: more than that many pages received in one second wait for the next look.
const maxOlderPages = 20

// MARK: bodies

// FetchBody fetches and keeps a message's whole body, its raw form downloaded by its blob.
func (s *JMAPSyncer) FetchBody(ctx context.Context, message model.MessageID) error {
	_, err := s.TakeBody(ctx, message)
	return err
}

// TakeBody is FetchBody with what it kept (nothing for a body held). The owner's own: it does not
// wait for the account's turn.
func (s *JMAPSyncer) TakeBody(ctx context.Context, message model.MessageID) (kept, error) {
	row, folder, blob, held, err := s.bodyTarget(ctx, message)
	if err != nil || held {
		return kept{}, err
	}
	c, err := s.client(ctx)
	if err != nil {
		return kept{}, err
	}
	data, err := c.Download(ctx, blob, maxJMAPBody)
	if err != nil {
		return kept{}, s.err(err)
	}
	return keepWhole(ctx, s.store, s.protections, s.Account(), row, folder.Kind, data, s.tell)
}

// takeWhole is TakeBody: JMAP's requests have no broker's roles.
func (s *JMAPSyncer) takeWhole(ctx context.Context, message model.MessageID, _ Role) (kept, error) {
	return s.TakeBody(ctx, message)
}

// bodyTarget is the message, its folder and its blob; held when its body is held already.
func (s *JMAPSyncer) bodyTarget(ctx context.Context, message model.MessageID) (model.MessageRow, model.Folder, string, bool, error) {
	if s.isRetired() {
		return model.MessageRow{}, model.Folder{}, "", false, jmapClosed()
	}
	row, err := s.store.Message(ctx, message)
	if err != nil {
		return model.MessageRow{}, model.Folder{}, "", false, storeErr(err)
	}
	if row.Account != s.Account().ID {
		return model.MessageRow{}, model.Folder{}, "", false, ErrNoSuchMessage
	}
	if row.HasBody {
		return row, model.Folder{}, "", true, nil
	}
	_, blob, ok, err := s.store.JMAPIDOf(ctx, message)
	if err != nil {
		return model.MessageRow{}, model.Folder{}, "", false, storeErr(err)
	}
	if row.UID == 0 || !ok || blob == "" {
		return model.MessageRow{}, model.Folder{}, "", false, ErrNotOnServer
	}
	folder, err := s.store.Folder(ctx, row.Folder)
	if err != nil {
		return model.MessageRow{}, model.Folder{}, "", false, storeErr(err)
	}
	return row, folder, blob, false, nil
}

// fetched is one body fetching ahead downloaded.
type fetched struct {
	id     model.MessageID
	row    model.MessageRow
	folder model.Folder
	data   []byte
	err    error
}

// FetchAhead downloads the bodies of ids by their blobs, several side by side within one less than
// the session's maxConcurrentRequests (at least one), spaced once the server has asked to wait
// (retry.Paced), and keeps each as it came (never
// decrypted), telling ask.Each of every message as it is kept. A message over ask.Limit is not fetched (errBodyTooLarge). It
// returns how many bodies it kept, early when ask.Yield closes.
func (s *JMAPSyncer) FetchAhead(ctx context.Context, _ model.FolderID, ids []model.MessageID, ask aheadAsk) (int, error) {
	if s.isRetired() {
		return 0, jmapClosed()
	}
	c, err := s.client(ctx)
	if err != nil {
		return 0, err
	}
	ask.Limit = max(1, min(ask.Limit, maxJMAPBody))
	// The downloads run side by side under one turn of the server's.
	end, ok := ask.turn(ctx)
	if !ok {
		return 0, &SyncError{Kind: KindCancelled, Err: ctx.Err()}
	}
	defer end()
	// One request of the session's is left to the owner, the queue and the sync: fetching ahead
	// never has them wait behind its downloads.
	width := max(1, c.Session().Limits.MaxConcurrentRequests-1)
	downloads, cancel := context.WithCancel(retry.Paced(ctx))
	defer cancel()
	results := make(chan fetched, len(ids))
	inFlight, count, stopped := 0, 0, false
	// told tells ask of one message; a stop ends the pass, the downloads under way let go of.
	told := func(id model.MessageID, k kept, err error) {
		if err == nil && len(k.ids) > 0 {
			count++
		}
		if !stopped && !ask.each(id, k, err) {
			stopped = true
			cancel()
		}
	}
	// group is what came and waits to be written: the bodies are written together (a group of
	// one folder's kind, aheadGroup at most, or what came within aheadGroupTime), as over IMAP.
	var group []aheadBody
	groupKind, flushed := model.FolderKind(""), time.Now()
	flush := func() {
		if len(group) == 0 {
			return
		}
		ks, err := keepAheadGroup(ctx, s.store, s.protections, s.Account(), groupKind, group, aheadTell(s.tell))
		for i, b := range group {
			var k kept
			if err == nil && i < len(ks) {
				k = ks[i]
			}
			told(b.row.ID, k, err)
		}
		group, flushed = nil, time.Now()
	}
	// arrive takes one download as it comes (unless the pass stopped) into the group, and writes
	// the group when it is full, its time is up or nothing more is coming.
	arrive := func() {
		f := <-results
		inFlight--
		if stopped {
			return
		}
		if f.err != nil {
			told(f.id, kept{}, f.err)
		} else {
			if len(group) > 0 && groupKind != f.folder.Kind {
				flush()
			}
			group, groupKind = append(group, aheadBody{row: f.row, raw: f.data}), f.folder.Kind
		}
		if len(group) >= aheadGroup || time.Since(flushed) >= aheadGroupTime || inFlight == 0 {
			flush()
		}
	}
	for _, id := range ids {
		// While other work waits for a request, nothing more is started: what is in flight is let
		// come first.
		for inFlight >= width || inFlight > 0 && c.Waiting() > 0 {
			if s.aheadWaits != nil {
				s.aheadWaits(inFlight)
			}
			arrive()
		}
		if stopped || ask.yielded() || ctx.Err() != nil || !mayGoOn(ctx) {
			break
		}
		switch ask.admit(id) {
		case aheadSkip:
			continue
		case aheadStop:
			stopped = true
			continue
		}
		row, folder, blob, held, err := s.bodyTarget(ctx, id)
		if err == nil && !held && row.Size > ask.Limit {
			err = errBodyTooLarge
		}
		if err != nil || held {
			told(id, kept{}, err)
			continue
		}
		inFlight++
		go func() {
			data, err := c.Download(downloads, blob, ask.Limit)
			switch {
			case errors.Is(err, jmap.ErrTooLarge):
				err = errBodyTooLarge
			case err != nil:
				err = s.err(err)
			}
			results <- fetched{id: id, row: row, folder: folder, data: data, err: err}
		}()
	}
	for inFlight > 0 {
		arrive()
	}
	if !stopped {
		flush()
	}
	if stopped {
		return count, errAheadStopped
	}
	return count, nil
}

// protectedTypes are the types of a part that makes a message signed or encrypted (RFC 1847,
// RFC 3156, RFC 8551): such a message is shown only from its exact bytes, never from its values.
var protectedTypes = []string{"multipart/signed", "multipart/encrypted", "application/pkcs7-mime",
	"application/x-pkcs7-mime", "application/pgp-encrypted", "application/pgp-signature", "application/pkcs7-signature",
	"application/x-pkcs7-signature"}

// OpenText is the owner's open of a message not held: its text parts' values (Email/get's
// fetchTextBodyValues and fetchHTMLBodyValues) are held as its parts, and shown is true; its blob
// is downloaded instead (shown false, what was kept in k) when it is small, signed or encrypted,
// of more text than is shown first, or its text is inline PGP.
func (s *JMAPSyncer) OpenText(ctx context.Context, message model.MessageID) (shown bool, k kept, err error) {
	row, _, _, held, err := s.bodyTarget(ctx, message)
	if err != nil || held {
		return false, kept{}, err
	}
	// A row held from before sizes were kept (size 0) is not taken for small: the Email's size
	// comes with its text values, and decides then.
	unsized := row.Size == 0 && !row.IsProtected
	if !textFirst(row) && !unsized {
		k, err := s.TakeBody(ctx, message)
		return false, k, err
	}
	c, err := s.client(ctx)
	if err != nil {
		return false, kept{}, err
	}
	jmapID, _, _, err := s.store.JMAPIDOf(ctx, message)
	if err != nil {
		return false, kept{}, storeErr(err)
	}
	got, _, _, err := c.Emails(ctx, []string{jmapID}, jmap.GetOptions{Properties: jmap.PropertiesText, TextValues: true,
		HTMLValues: true, MaxValueBytes: maxTextBytes})
	if err != nil {
		return false, kept{}, s.err(err)
	}
	if unsized && (len(got) != 1 || got[0].Size <= textFirstOver) {
		k, err := s.TakeBody(ctx, message)
		return false, k, err
	}
	var parts []store.Part
	if len(got) == 1 {
		parts = valueParts(got[0])
	}
	if len(parts) == 0 || inlineProtected(parts) {
		k, err := s.TakeBody(ctx, message)
		return false, k, err
	}
	if err := s.store.SetParts(ctx, message, parts); err != nil {
		return false, kept{}, storeErr(err)
	}
	return true, kept{}, nil
}

// valueParts is an email's text and HTML parts' values as parts to hold, each with a MIME header
// that reads it as the UTF-8 text the server decoded it to; none when the email is signed or
// encrypted, its structure was not read whole (empty or cut: a protected part may be past the cut),
// has more text parts than maxTextParts, or a value came cut short or undecodable.
func valueParts(e jmap.Email) []store.Part {
	if !e.WholeStructure || len(e.Types) == 0 ||
		slices.ContainsFunc(e.Types, func(t string) bool { return slices.Contains(protectedTypes, t) }) {
		return nil
	}
	var out []store.Part
	seen := map[string]bool{}
	for _, p := range slices.Concat(e.TextBody, e.HTMLBody) {
		if seen[p.PartID] || p.PartID == "" {
			continue
		}
		seen[p.PartID] = true
		if p.Type != "text/plain" && p.Type != "text/html" {
			continue
		}
		v, ok := e.BodyValues[p.PartID]
		if !ok || v.IsTruncated || v.EncodingProblem || len(seen) > maxTextParts {
			return nil
		}
		head := "Content-Type: " + p.Type + "; charset=utf-8\r\nContent-Transfer-Encoding: 8bit\r\n\r\n"
		section := "jmap." + p.PartID
		out = append(out, store.Part{Section: section + mimeSuffix, Data: []byte(head)},
			store.Part{Section: section, Data: []byte(v.Value), Decoded: true})
	}
	return out
}

// FetchNewInvitations fetches the bodies of the Inbox's invitations held without one.
func (s *JMAPSyncer) FetchNewInvitations(ctx context.Context, folder model.FolderID) error {
	return fetchNewInvitations(ctx, s.store, s.Account().ID, folder, s.FetchBody)
}

// MARK: search

// jmapQuery is a server query as an Email/query, in the mailboxes given (any but those excluded
// when none are): every condition must hold, and a person is any of the directions asked. Days
// are asked two days wider, as IMAP's are.
func (q ServerQuery) jmapQuery(in, except []string, limit int) jmap.Query {
	out := jmap.Query{InMailboxes: in, Text: nonEmpty(q.Words), Subject: words(q.Subject), People: q.addresses(),
		Flagged: q.Flagged, Limit: limit}
	if len(in) == 0 {
		out.OtherThan = except
	}
	if !q.After.IsZero() {
		out.After = q.After.AddDate(0, 0, -2)
	}
	if !q.Before.IsZero() {
		out.Before = q.Before.AddDate(0, 0, 2)
	}
	if q.Unread != nil {
		out.Seen = new(!*q.Unread)
	}
	switch q.Direction {
	case DirectionFrom:
		out.PeopleIn = []string{"from"}
	case DirectionTo:
		out.PeopleIn = []string{"to", "cc"}
	}
	return out
}

// SearchServer searches the account's mail on the server for q in one request (Email/query across
// the mailboxes searched, and Email/get of what it found by back-reference), and brings in up to
// limit matches it did not hold, newest first: an Email in several mailboxes searched comes into
// each. It returns their ids. The search is asked outside the account's turn (a queued send does
// not wait behind a slow one); only what it brings in is written in the turn. A folder whose mail
// held from IMAP is not matched yet (a move to JMAP under way) is left out: an Email brought in
// there would leave its held row unmatched, and the match would take that row for gone.
func (s *JMAPSyncer) SearchServer(ctx context.Context, q ServerQuery, limit int) ([]model.MessageID, error) {
	if !q.asks() || limit <= 0 {
		return nil, nil
	}
	if s.isRetired() {
		return nil, jmapClosed()
	}
	c, err := s.client(ctx)
	if err != nil {
		return nil, err
	}
	all, err := s.store.Folders(ctx, s.Account().ID)
	if err != nil {
		return nil, storeErr(err)
	}
	searched := map[string]model.Folder{}
	var in, except []string
	for _, f := range all {
		box, _, ok, err := s.store.JMAPFolder(ctx, f.ID)
		if err != nil {
			return nil, storeErr(err)
		}
		if !ok {
			continue
		}
		matching, err := s.matching(ctx, f.ID)
		if err != nil {
			return nil, err
		}
		looked := !matching && slices.Contains(searchedKinds, f.Kind) && (len(q.Folders) == 0 || slices.Contains(q.Folders, f.ID))
		switch {
		case looked:
			searched[box] = f
			if len(q.Folders) > 0 {
				in = append(in, box)
			}
		case len(q.Folders) == 0:
			except = append(except, box)
		}
	}
	if len(searched) == 0 {
		return nil, nil
	}
	emails, _, err := c.QueryEmails(ctx, q.jmapQuery(in, except, limit), jmap.GetOptions{Properties: jmap.PropertiesRow})
	if errors.Is(err, jmap.ErrSessionStale) && ctx.Err() == nil {
		// The session out of date: asked once more on the session read again.
		if c, err = s.client(ctx); err != nil {
			return nil, err
		}
		emails, _, err = c.QueryEmails(ctx, q.jmapQuery(in, except, limit), jmap.GetOptions{Properties: jmap.PropertiesRow})
	}
	if err != nil {
		return nil, s.err(err)
	}
	byFolder := map[model.FolderID][]jmap.Email{}
	folderOf := map[model.FolderID]model.Folder{}
	var order []model.FolderID
	for _, e := range emails {
		for _, box := range e.MailboxIDs {
			f, ok := searched[box]
			if !ok {
				continue
			}
			if _, seen := byFolder[f.ID]; !seen {
				order = append(order, f.ID)
				folderOf[f.ID] = f
			}
			byFolder[f.ID] = append(byFolder[f.ID], e)
		}
	}
	var found []model.MessageID
	err = s.exclusive(ctx, func(ctx context.Context) error {
		found = nil
		for _, id := range order {
			if len(found) >= limit {
				break
			}
			// Asked again in the turn: a folder a move began matching meanwhile is left alone.
			if matching, err := s.matching(ctx, id); err != nil || matching {
				if err != nil {
					return err
				}
				continue
			}
			list := byFolder[id]
			ids, err := s.storeEmails(ctx, c, folderOf[id], nil, list[:min(len(list), limit-len(found))], false)
			if err != nil {
				return err
			}
			found = append(found, ids...)
		}
		return nil
	})
	return found, err
}

// matching is whether the folder still has mail held from IMAP not matched to its Emails yet.
func (s *JMAPSyncer) matching(ctx context.Context, folder model.FolderID) (bool, error) {
	left, err := s.store.MoveCandidates(ctx, folder, 1)
	return len(left) > 0, storeErr(err)
}

// ForgetFound lets go of messages a server search brought in, as Syncer's does.
func (s *JMAPSyncer) ForgetFound(ctx context.Context, ids []model.MessageID) ([]model.MessageID, error) {
	var gone []model.MessageID
	err := s.exclusive(ctx, func(ctx context.Context) error {
		var err error
		gone, err = forgetFound(ctx, s.store, s.Account().ID, s.now(), s.tell, ids)
		return err
	})
	return gone, err
}

// MARK: keeping up

// jmapWatchRetry is the first wait before the event source is opened again after it broke,
// doubled each time up to jmapWatchRetryMax.
const (
	jmapWatchRetry    = time.Second
	jmapWatchRetryMax = 5 * time.Minute
)

// watchRetries are the first and the longest wait before the event source is opened again.
func (s *JMAPSyncer) watchRetries() (first, longest time.Duration) {
	first, longest = jmapWatchRetry, jmapWatchRetryMax
	if s.watchRetry > 0 {
		first = s.watchRetry
	}
	if s.watchRetryMax > 0 {
		longest = s.watchRetryMax
	}
	return first, longest
}

// jmapWatchStayed is how long a stream must stay up before the wait after it ends starts again
// from jmapWatchRetry: one answered and closed at once keeps the waits growing. Well under a
// minute, the time a proxy commonly gives a long answer, so a stream it cuts each minute is
// opened again at once.
const jmapWatchStayed = 30 * time.Second

// Idle waits for the event source to tell that the account's mail changed, for up to the idle
// timeout; true when it did. The event source is read on its own for as long as the syncer lives
// (watch), so a change between two waits is not missed; when it opens (again) the state may have
// moved while it was closed, which counts as a change.
func (s *JMAPSyncer) Idle(ctx context.Context, _ model.FolderID) (bool, error) {
	if s.isRetired() {
		return false, jmapClosed()
	}
	// A run that ended (a pause, a stop) opens nothing again.
	if ctx.Err() != nil {
		return false, nil
	}
	s.watch()
	t := time.NewTimer(s.idleTimeout)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false, nil
	case <-t.C:
		return false, nil
	case <-s.changed:
		return true, nil
	}
}

// watch starts reading the event source, unless it is read already.
func (s *JMAPSyncer) watch() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.watching || s.retired {
		return
	}
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	s.watching, s.stopWatch, s.watchDone = true, stop, done
	go func() {
		defer close(done)
		s.readEvents(ctx)
		// Ended on its own (a refused sign-in): the next Idle opens it again.
		s.mu.Lock()
		if s.watchDone == done {
			s.watching, s.stopWatch = false, nil
		}
		s.mu.Unlock()
		stop()
	}()
}

// signal tells a waiting Idle that the mail changed.
func (s *JMAPSyncer) signal() {
	select {
	case s.changed <- struct{}{}:
	default:
	}
}

// readEvents reads the event source until ctx ends, opening it again after it broke, waiting
// jmapWatchRetry at first and twice as long each time up to jmapWatchRetryMax, each wait up to
// half as long again at random so many clients do not come back at once; a stream that stayed up
// jmapWatchStayed starts the waits over. A refused sign-in
// ends it: asking again with the same credential is refused again, and the next sync that signs
// in opens it anew. A failure to open it is noted; a stream that opened and ended is only logged.
func (s *JMAPSyncer) readEvents(ctx context.Context) {
	retry, longest := s.watchRetries()
	delay := retry
	// noted is the code of the failure last noted, "" once a stream opened: a failure is noted once
	// while it fails the same.
	noted := ""
	ping := s.eventSourcePing(ctx)
	// cut is the quiet of the last stream that looked cut for being quiet, 0 for none.
	var cut time.Duration
	for try := 1; ctx.Err() == nil; try++ {
		started := s.now()
		// opened is when the stream opened, heard when it last sent a line; ended when it ended.
		var opened, heard, ended time.Time
		c, err := s.client(ctx)
		if err == nil {
			err = c.Watch(ctx, []string{"Email", "Mailbox"}, ping, func() {
				opened = s.now()
				heard = opened
				s.signal()
			}, func() { heard = s.now() }, func(changed map[string]string) {
				if changed["Email"] != "" || changed["Mailbox"] != "" {
					s.signal()
				}
			})
			ended = s.now()
			if !opened.IsZero() {
				noted, try = "", 1
			}
			if !opened.IsZero() && ended.Sub(opened) >= jmapWatchStayed {
				delay = retry
			}
			if errors.Is(err, jmap.ErrAuth) {
				s.accounts.JMAPRefused(s.Account())
			}
		}
		if err != nil && ctx.Err() == nil {
			if opened.IsZero() {
				noted = s.noteWatchFailure(err, noted, try, s.now().Sub(started))
			} else {
				s.noteWatchEnd(err, ended.Sub(opened))
				// Wall time (Round(0)): a device asleep while the stream was quiet counts it.
				ping, cut = s.lowerPing(ctx, err, ping, cut, ended.Round(0).Sub(heard.Round(0)))
			}
		}
		if errors.Is(err, jmap.ErrAuth) || errors.Is(err, ErrNeedsSignIn) {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-s.waitToWatch(ctx, delay+rand.N(delay/2+1)):
		}
		delay = min(delay*2, longest)
	}
}

// noteWatchFailure logs and journals the event source's failure err, met at its try-th opening
// after took, unless it is the failure last noted (noted, its code); it answers the code now
// noted. Its code says what failed, never the server's words.
func (s *JMAPSyncer) noteWatchFailure(err error, noted string, try int, took time.Duration) string {
	se := asSync(jmapErr(err))
	code := se.Code()
	if se.Kind == KindCancelled || code == noted {
		return noted
	}
	id := s.Account().ID
	if s.log != nil {
		s.log.Info("event source failed", "account", string(id), "protocol", "jmap", "command", "GET", "code", code,
			"ms", took.Milliseconds(), "attempt", try)
	}
	if s.journal != nil {
		s.journal.NoteSync(id, AreaMail, code, failure.Of(se))
	}
	return code
}

// eventSourcePing is the ping the account's event source is asked for: the one kept for it
// (SettingEventSourcePing), else jmapPing; never under jmapPingLeast nor over jmapPing.
func (s *JMAPSyncer) eventSourcePing(ctx context.Context) time.Duration {
	held, ok, err := s.store.AccountSetting(ctx, s.Account().ID, store.SettingEventSourcePing)
	if err != nil || !ok {
		return jmapPing
	}
	seconds, err := strconv.Atoi(held)
	if err != nil {
		return jmapPing
	}
	least, most := int(jmapPingLeast/time.Second), int(jmapPing/time.Second)
	return time.Duration(min(max(seconds, least), most)) * time.Second
}

// lowerPing is the ping to ask for after a stream that opened ended with err, quiet for quiet, and
// the quiet of the last stream that looked cut for being quiet (cut, 0 for none). A stream broken
// quiet for at least jmapPingLeast yet before its ping was due looks cut for being quiet; when the
// one before it did too, quiet as long within jmapCutAgree, a limit on quiet connections (a
// proxy's) cuts them, so the ping is lowered to half that quiet, never under jmapPingLeast, and
// kept for the account. A network breaking by chance seldom does so twice at the same quiet.
func (s *JMAPSyncer) lowerPing(ctx context.Context, err error, ping, cut, quiet time.Duration) (time.Duration, time.Duration) {
	if !errors.Is(err, jmap.ErrTransport) || quiet < jmapPingLeast || quiet >= ping {
		return ping, 0
	}
	if cut == 0 || (quiet-cut).Abs() > jmapCutAgree {
		return ping, quiet
	}
	lower := max((quiet / 2).Truncate(time.Second), jmapPingLeast)
	if lower >= ping {
		return ping, 0
	}
	id := s.Account().ID
	if s.log != nil {
		s.log.Info("event source ping lowered", "account", string(id), "quiet_ms", quiet.Milliseconds(), "ping_s", int(lower/time.Second))
	}
	// Kept in the account's turn, so a reset (which renews the syncer in it) is never undone by an
	// old one; apart from the reader, which opens the stream again meanwhile. The watch stopping
	// while it waits for the turn does not drop it: what was learned is kept all the same.
	go func() {
		err := s.exclusive(context.WithoutCancel(ctx), func(ctx context.Context) error {
			return s.store.SetAccountSetting(ctx, id, store.SettingEventSourcePing, strconv.Itoa(int(lower/time.Second)))
		})
		if err != nil && s.log != nil {
			s.log.Info("event source ping not kept", "account", string(id), "err", err)
		}
	}()
	return lower, 0
}

// noteWatchEnd logs the end of an event source that opened and stayed up for lasted: it is opened
// again, no failure of the account's mail, so nothing is journaled.
func (s *JMAPSyncer) noteWatchEnd(err error, lasted time.Duration) {
	se := asSync(jmapErr(err))
	if se.Kind == KindCancelled || s.log == nil {
		return
	}
	s.log.Info("event source ended", "account", string(s.Account().ID), "protocol", "jmap", "code", se.Code(),
		"ms", lasted.Milliseconds())
}

// waitToWatch is the wait of d before the event source is opened again: watchWait, else a timer
// stopped when ctx ends.
func (s *JMAPSyncer) waitToWatch(ctx context.Context, d time.Duration) <-chan time.Time {
	if s.watchWait != nil {
		return s.watchWait(d)
	}
	t := time.NewTimer(d)
	context.AfterFunc(ctx, func() { t.Stop() })
	return t.C
}

// Disconnect stops reading the event source and waits (up to jmapStopWait) for the reader to end;
// the next Idle opens it again.
func (s *JMAPSyncer) Disconnect() {
	s.mu.Lock()
	if s.stopWatch != nil {
		s.stopWatch()
		s.stopWatch = nil
	}
	s.watching = false
	done := s.watchDone
	s.mu.Unlock()
	if done == nil {
		return
	}
	t := time.NewTimer(jmapStopWait)
	defer t.Stop()
	select {
	case <-done:
	case <-t.C:
	}
}

// jmapStopWait bounds how long Disconnect waits for the event source's reader to end.
const jmapStopWait = 5 * time.Second

// Retire stops the syncer for good: it does nothing more.
func (s *JMAPSyncer) Retire() {
	s.Disconnect()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.retired = true
}
