// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/accounts"
	"github.com/outwright/outwright-engine/store"
)

// Blocked senders (L102). An account's list is kept in the store at once (Block, Unblock) and
// brought to its server behind: a Sieve script over JMAP or ManageSieve, or a Graph inbox rule,
// whichever the account's server answers first (probe); where none does, the engine moves a
// blocked sender's new Inbox mail to Junk as it syncs (SortNew).

// ManageSievePort is ManageSieve's port (RFC 5804 §1.8).
const ManageSievePort = 4190

const (
	// probeWait bounds one look for a server path: a server that takes the connection and says
	// nothing decides nothing.
	probeWait = 20 * time.Second
	// maxProbeTimeouts is how many looks in a row that heard nothing from ManageSieve decide the
	// engine path.
	maxProbeTimeouts = 3
	// flushWait bounds one flush of an account's list behind the owner.
	flushWait = time.Minute
	// graphRuleName is the Graph rule Outwright keeps its blocked senders in.
	graphRuleName = "Outwright blocked senders"
	// sieveScriptName is the script Outwright makes when the account has no active script.
	sieveScriptName = "outwright"
	// wsaeConnRefused is Windows' "connection refused" (WSAECONNREFUSED).
	wsaeConnRefused = syscall.Errno(10061)
)

var (
	// errScriptRefused is a script or a rule the server refused: the account falls back to the
	// engine path.
	errScriptRefused = errors.New("mail: the server refused the block")
	// errStale is a write under a state the server no longer holds: read again, once.
	errStale = errors.New("mail: the server's list changed meanwhile")
)

// Arrival is a new message a sync brought into a folder: its row, its From address, its
// Message-ID header and when it arrived (IMAP's INTERNALDATE, JMAP's receivedAt, Graph's
// receivedDateTime).
type Arrival struct {
	ID        model.MessageID
	From      string
	MessageID string
	Received  time.Time
}

// Blocks keeps each account's blocked senders: in the store at once, on the account's server
// behind, and, where the server cannot filter, by moving new mail as it syncs.
type Blocks struct {
	// SievePort is where an account's ManageSieve listens on its IMAP host; nil is ManageSievePort.
	SievePort func(model.Account) uint16

	store     *store.Store
	accounts  *accounts.Service
	graphBase func(model.Account) string
	now       func() time.Time
	log       *slog.Logger
	// later runs work behind the owner (Coordinator.Later); queue makes a change as the owner's.
	later func(context.Context, func(context.Context)) bool
	queue *Queue
	// probeAfter fires when one look for ManageSieve has waited probeWait; nil is time.After.
	// The tests fire it by hand.
	probeAfter func(time.Duration) <-chan time.Time
	// connected, when set (by tests), is called with the look's context once ManageSieve's
	// Connect has returned.
	connected func(context.Context)
	// changed tells that an account's list changed behind the owner; nil tells nobody.
	changed func(model.AccountID)

	mu sync.Mutex
	// flushing is each account's turn to flush: one flush at a time.
	flushing map[string]*sync.Mutex
	// behind is the accounts with a flush waiting behind the owner.
	behind map[string]bool
	// noSieve is when each account's host was found without ManageSieve: neither feature asks it
	// again for noSieveFor.
	noSieve map[model.AccountID]time.Time
}

// noSieveFor is how long a host found without ManageSieve is not asked again.
const noSieveFor = time.Hour

// knownNoSieve is whether the account's host was found without ManageSieve within noSieveFor.
func (b *Blocks) knownNoSieve(account model.AccountID) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	at, ok := b.noSieve[account]
	return ok && b.now().Sub(at) < noSieveFor
}

// noteNoSieve keeps that the account's host has no ManageSieve.
func (b *Blocks) noteNoSieve(account model.AccountID) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.noSieve[account] = b.now()
}

// blockServer is the list on one server path.
type blockServer interface {
	// read is the server's list as it stands.
	read(ctx context.Context) ([]string, error)
	// write makes the server's list addrs, against what read last found: errScriptRefused when
	// the server refuses it, errStale when it changed meanwhile.
	write(ctx context.Context, addrs []string) error
	// regionMayVanish is whether the list is a region of the owner's script, which a filter editor
	// that rewrites the script may drop: a list gone there is not taken for an unblock.
	regionMayVanish() bool
	close()
}

func newBlocks(c *Coordinator) *Blocks {
	b := &Blocks{
		SievePort: c.cfg.SievePort, store: c.cfg.Store, accounts: c.cfg.Accounts, graphBase: c.cfg.GraphBase,
		now: c.cfg.Now, log: c.log, later: c.Later, queue: c.Queue(),
		flushing: map[string]*sync.Mutex{}, behind: map[string]bool{}, noSieve: map[model.AccountID]time.Time{},
	}
	if c.cfg.Events != nil {
		b.changed = c.cfg.Events.Blocked
	}
	return b
}

// Blocks is the accounts' blocked senders.
func (c *Coordinator) Blocks() *Blocks { return c.blocks }

// Block blocks an address for an account at once, and brings it to the account's server behind.
// An address model.BlockAddress refuses is refused.
func (b *Blocks) Block(ctx context.Context, account, address string) error {
	if err := b.store.BlockSender(ctx, account, address, b.now()); err != nil {
		return storeErr(err)
	}
	b.flushBehind(ctx, account)
	return nil
}

// Unblock takes an address off an account's list at once, and off its server behind.
func (b *Blocks) Unblock(ctx context.Context, account, address string) error {
	if err := b.store.UnblockSender(ctx, account, address); err != nil {
		return storeErr(err)
	}
	b.flushBehind(ctx, account)
	return nil
}

// List is every account's blocked senders as held here, at once; each account's list is brought
// in step with its server behind.
func (b *Blocks) List(ctx context.Context) ([]model.BlockedSender, error) {
	list, err := b.store.AllBlockedSenders(ctx)
	if err != nil {
		return nil, storeErr(err)
	}
	all, err := b.store.Accounts(ctx)
	if err != nil {
		return list, nil
	}
	for _, a := range all {
		b.flushBehind(ctx, string(a.ID))
	}
	return list, nil
}

// flushDue flushes the account behind when changes to its list wait for its server.
func (b *Blocks) flushDue(ctx context.Context, account model.AccountID) {
	if changes, err := b.store.BlockChanges(ctx, string(account)); err == nil && len(changes) > 0 {
		b.flushBehind(ctx, string(account))
	}
}

// flushBehind flushes the account behind the owner, once however often it is asked meanwhile.
func (b *Blocks) flushBehind(ctx context.Context, account string) {
	b.mu.Lock()
	if b.behind[account] {
		b.mu.Unlock()
		return
	}
	b.behind[account] = true
	b.mu.Unlock()
	begun := b.later(ctx, func(ctx context.Context) {
		b.mu.Lock()
		delete(b.behind, account)
		b.mu.Unlock()
		ctx, cancel := context.WithTimeout(ctx, flushWait)
		defer cancel()
		a, err := b.store.Account(ctx, model.AccountID(account))
		if err != nil {
			return
		}
		if err := b.Flush(ctx, a); err != nil {
			b.log.Info("blocked senders", "account", account, "code", asSync(err).Code())
		}
	})
	if !begun {
		b.mu.Lock()
		delete(b.behind, account)
		b.mu.Unlock()
	}
}

// turn is the account's turn to flush.
func (b *Blocks) turn(account string) *sync.Mutex {
	b.mu.Lock()
	defer b.mu.Unlock()
	m, ok := b.flushing[account]
	if !ok {
		m = &sync.Mutex{}
		b.flushing[account] = m
	}
	return m
}

// Flush brings the account's list and its server's in step: the path chosen first while none is,
// the server's list read, the changes queued here laid over it, written when that changed it, and
// the account's list made the server's. A path the server refuses falls back to the engine's. An
// error leaves the changes queued.
func (b *Blocks) Flush(ctx context.Context, a model.Account) error {
	account := string(a.ID)
	t := b.turn(account)
	t.Lock()
	defer t.Unlock()
	path, _, err := b.store.BlockPath(ctx, account)
	if err != nil {
		return storeErr(err)
	}
	var srv blockServer
	switch {
	case path == model.BlockPathUndecided:
		if path, srv, err = b.probe(ctx, a); err != nil {
			return err
		}
	case path.OnServer():
		if srv, err = b.open(ctx, a, path); err != nil {
			return b.fellBack(ctx, a, nil, err)
		}
	}
	if srv == nil {
		return b.settleHere(ctx, account)
	}
	defer srv.close()
	for attempt := 0; ; attempt++ {
		changes, err := b.store.BlockChanges(ctx, account)
		if err != nil {
			return storeErr(err)
		}
		held, err := srv.read(ctx)
		if err != nil {
			return b.fellBack(ctx, a, srv, err)
		}
		base := held
		if len(held) == 0 && srv.regionMayVanish() {
			// The list here wins over a region that vanished: it is written back.
			if base, err = b.localList(ctx, account); err != nil {
				return err
			}
		}
		want := applyChanges(base, changes)
		if !sameSet(held, want) {
			err = srv.write(ctx, want)
			if errors.Is(err, errStale) && attempt == 0 {
				continue
			}
			if err != nil {
				return b.fellBack(ctx, a, srv, err)
			}
		}
		return b.settle(ctx, account, want, changes)
	}
}

// settle settles the account's list as the server holds it (server) with the changes applied, and
// tells it when that changed the list here: what the owner did here is known already, what came
// from elsewhere is not.
func (b *Blocks) settle(ctx context.Context, account string, server []string, applied []model.BlockChange) error {
	before, err := b.localList(ctx, account)
	if err != nil {
		return err
	}
	if err := b.store.SettleBlocks(ctx, account, server, applied, b.now()); err != nil {
		return storeErr(err)
	}
	after, err := b.localList(ctx, account)
	if err != nil {
		return err
	}
	if !sameSet(before, after) && b.changed != nil {
		b.changed(model.AccountID(account))
	}
	return nil
}

// fellBack is a server path's failure: a definite refusal moves the account to the engine path
// (its list kept), anything else is returned and decides nothing. Before it moves, Outwright's
// block is taken off srv (nil: not open) as far as the server lets it, its regions out of the
// script, its own script or rule deleted, so no unblock is left to a server no longer written to.
func (b *Blocks) fellBack(ctx context.Context, a model.Account, srv blockServer, err error) error {
	if !errors.Is(err, errScriptRefused) {
		return err
	}
	if srv != nil {
		if _, rerr := srv.read(ctx); rerr == nil {
			if werr := srv.write(ctx, nil); werr != nil {
				b.log.Info("blocked senders", "account", string(a.ID), "code", asSync(werr).Code())
			}
		}
	}
	if err := b.store.SetBlockPath(ctx, string(a.ID), model.BlockPathEngine, false); err != nil {
		return storeErr(err)
	}
	return b.settleHere(ctx, string(a.ID))
}

// settleHere settles the changes queued on the engine path, where the list here is the list.
func (b *Blocks) settleHere(ctx context.Context, account string) error {
	changes, err := b.store.BlockChanges(ctx, account)
	if err != nil {
		return storeErr(err)
	}
	if len(changes) == 0 {
		return nil
	}
	held, err := b.localList(ctx, account)
	if err != nil {
		return err
	}
	return storeErr(b.store.SettleBlocks(ctx, account, held, changes, b.now()))
}

// localList is the account's list as held here.
func (b *Blocks) localList(ctx context.Context, account string) ([]string, error) {
	list, err := b.store.BlockedSenders(ctx, account)
	if err != nil {
		return nil, storeErr(err)
	}
	held := make([]string, 0, len(list))
	for _, s := range list {
		held = append(held, s.Address)
	}
	return held, nil
}

// probe finds the account's path, in the order JMAP Sieve, ManageSieve on its IMAP host, a Graph
// inbox rule, the engine, and keeps it; a server that gave no definite answer is an error and
// decides nothing. The path's server comes open, nil for the engine's.
func (b *Blocks) probe(ctx context.Context, a model.Account) (model.BlockPath, blockServer, error) {
	path, srv, err := b.find(ctx, a)
	if err != nil {
		return model.BlockPathUndecided, nil, err
	}
	if err := b.store.SetBlockPath(ctx, string(a.ID), path, false); err != nil {
		if srv != nil {
			srv.close()
		}
		return model.BlockPathUndecided, nil, storeErr(err)
	}
	return path, srv, nil
}

func (b *Blocks) find(ctx context.Context, a model.Account) (model.BlockPath, blockServer, error) {
	if a.MailVia == model.MailViaGraph {
		srv, err := b.openGraph(ctx, a)
		if errors.Is(err, errScriptRefused) {
			return model.BlockPathEngine, nil, nil
		}
		if err != nil {
			return model.BlockPathUndecided, nil, err
		}
		return model.BlockPathGraphRule, srv, nil
	}
	if a.MailVia == model.MailViaJMAP {
		srv, err := b.openJMAP(ctx, a)
		switch {
		case err == nil:
			return model.BlockPathJMAPSieve, srv, nil
		case !errors.Is(err, errNoSieve):
			return model.BlockPathUndecided, nil, err
		}
	}
	waiting, cancel := b.probing(ctx)
	defer cancel()
	srv, err := b.openManageSieve(waiting, a)
	switch {
	case err == nil:
		return model.BlockPathManageSieve, srv, nil
	case errors.Is(err, errNoSieve):
		return model.BlockPathEngine, nil, nil
	}
	// A host that drops the port never answers: after maxProbeTimeouts looks in a row that heard
	// nothing at all it is the engine's, so no sync pays for the look again.
	silent := errors.Is(err, errNoAnswer) && ctx.Err() == nil
	n, nerr := b.store.NoteBlockProbe(ctx, string(a.ID), silent)
	if nerr == nil && silent && n >= maxProbeTimeouts {
		return model.BlockPathEngine, nil, nil
	}
	return model.BlockPathUndecided, nil, err
}

// open is the server of a path decided before.
func (b *Blocks) open(ctx context.Context, a model.Account, path model.BlockPath) (blockServer, error) {
	var srv blockServer
	var err error
	switch path {
	case model.BlockPathJMAPSieve:
		srv, err = b.openJMAP(ctx, a)
	case model.BlockPathManageSieve:
		srv, err = b.openManageSieve(ctx, a)
	default:
		srv, err = b.openGraph(ctx, a)
	}
	// A server that no longer answers as it did (restarting, say) decides nothing: only a refusal
	// of the block itself moves the account to the engine path.
	return srv, err
}

// probing is the context of one look for ManageSieve: once probeWait has passed it ends as a
// deadline does, its cause context.DeadlineExceeded.
func (b *Blocks) probing(ctx context.Context) (context.Context, context.CancelFunc) {
	after := b.probeAfter
	if after == nil {
		after = time.After
	}
	waiting, cancel := context.WithCancelCause(ctx)
	passed := after(probeWait)
	go func() {
		select {
		case <-passed:
			cancel(context.DeadlineExceeded)
		case <-waiting.Done():
		}
	}()
	return waiting, func() { cancel(context.Canceled) }
}

// errNoAnswer is a ManageSieve host that never answered: no connection, or no greeting, in time.
var errNoAnswer = errors.New("mail: ManageSieve never answered")

// errNoSieve is a definite no from a Sieve server: no capability, no ManageSieve, no STARTTLS,
// no fileinto, a refused sign-in.
var errNoSieve = errors.New("mail: the server keeps no Sieve script for the account")

// connRefused is a connection the host refused: nothing listens there.
func connRefused(err error) bool {
	return errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, wsaeConnRefused)
}

// junkFolder is the account's Junk folder, false when it has none.
func (b *Blocks) junkFolder(ctx context.Context, account model.AccountID) (model.Folder, bool) {
	folders, err := b.store.Folders(ctx, account)
	if err != nil {
		return model.Folder{}, false
	}
	for _, f := range folders {
		if f.Kind == model.FolderJunk {
			return f, true
		}
	}
	return model.Folder{}, false
}

// applyChanges is held with the changes laid over it, each address once, held's order first.
func applyChanges(held []string, changes []model.BlockChange) []string {
	removed := map[string]bool{}
	added := []string{}
	for _, c := range changes {
		if c.Remove {
			removed[c.Address] = true
		} else {
			added = append(added, c.Address)
		}
	}
	out := []string{}
	seen := map[string]bool{}
	for _, a := range slices.Concat(held, added) {
		key, ok := model.BlockAddress(a)
		if !ok {
			// Left as the server holds it: only what Outwright can take off is changed.
			key = a
		}
		if seen[key] || removed[key] {
			continue
		}
		seen[key] = true
		out = append(out, key)
		if len(out) >= store.MaxBlockedSenders {
			break
		}
	}
	return out
}

// sameSet is whether a and b hold the same addresses.
func sameSet(a, b []string) bool {
	x, y := slices.Clone(a), slices.Clone(b)
	slices.Sort(x)
	slices.Sort(y)
	return slices.Equal(slices.Compact(x), slices.Compact(y))
}

// SortNew moves the arrivals in the account's Inbox from a blocked sender to Junk, with the junk
// report, where the server does not filter (the engine path, none decided yet, or a block not on
// the server yet): only mail that arrived in the second its sender was blocked or after, and each message (by
// Message-ID) once, so mail the owner took back stays.
func (b *Blocks) SortNew(ctx context.Context, account string, folder model.FolderKind, arrivals []Arrival) error {
	_, err := b.sortNew(ctx, account, folder, arrivals)
	return err
}

// sortNew is SortNew, with the messages it moved.
func (b *Blocks) sortNew(ctx context.Context, account string, folder model.FolderKind, arrivals []Arrival) ([]model.MessageID, error) {
	if folder != model.FolderInbox || len(arrivals) == 0 {
		return nil, nil
	}
	path, _, err := b.store.BlockPath(ctx, account)
	if err != nil {
		return nil, storeErr(err)
	}
	// On a server path the server filters what it holds; a block not on it yet is the engine's.
	var waiting map[string]bool
	if path.OnServer() {
		adds, err := b.store.PendingBlockAdds(ctx, account)
		if err != nil || len(adds) == 0 {
			return nil, storeErr(err)
		}
		waiting = make(map[string]bool, len(adds))
		for _, a := range adds {
			waiting[a] = true
		}
	}
	list, err := b.store.BlockedSenders(ctx, account)
	if err != nil || len(list) == 0 {
		return nil, storeErr(err)
	}
	since := make(map[string]time.Time, len(list))
	for _, s := range list {
		if waiting == nil || waiting[s.Address] {
			since[s.Address] = s.BlockedAt
		}
	}
	var moved []model.MessageID
	for _, arr := range arrivals {
		from, ok := model.BlockAddress(arr.From)
		if !ok {
			continue
		}
		at, blocked := since[from]
		// Both are whole seconds: a message of the block's own second is no older than the block.
		if !blocked || arr.Received.Before(at) {
			continue
		}
		key := movedKey(arr, from)
		done, err := b.store.BlockedMoved(ctx, account, key)
		if err != nil {
			return moved, storeErr(err)
		}
		if done {
			continue
		}
		// Noted once the move is made: a move that failed is made when the message comes again.
		if _, err := b.queue.Do(ctx, model.MoveReported(arr.ID, model.FolderJunk, model.ReportJunk)); err != nil {
			return moved, err
		}
		moved = append(moved, arr.ID)
		if _, err := b.store.NoteBlockedMove(ctx, account, key, b.now()); err != nil {
			return moved, storeErr(err)
		}
	}
	return moved, nil
}

// movedKey is what the store remembers a moved message by: its Message-ID, or, for one without,
// its sender and when it arrived.
func movedKey(arr Arrival, from string) string {
	if arr.MessageID != "" && len(arr.MessageID) <= store.MaxBlockedMessageID {
		return arr.MessageID
	}
	return "no-id:" + from + ":" + strconv.FormatInt(arr.Received.Unix(), 10)
}

// sortStored passes a sync's new rows of folder to SortNew, each with when it arrived on the server
// (received, parallel to rows; the row's date where it holds none), never its Date header, which
// the sender writes, and answers ids without those it moved. A sync sorts before it tells its new
// rows, so nothing announces a blocked sender's mail. What it fails with is logged, and holds up
// no sync.
func (b *Blocks) sortStored(ctx context.Context, folder model.Folder, ids []model.MessageID, rows []model.MessageRow, received []time.Time) []model.MessageID {
	if b == nil || folder.Kind != model.FolderInbox {
		return ids
	}
	arrivals := make([]Arrival, 0, len(ids))
	for i, id := range ids {
		if i >= len(rows) {
			break
		}
		r := rows[i]
		at := r.Date
		if i < len(received) && !received[i].IsZero() {
			at = received[i]
		}
		arrivals = append(arrivals, Arrival{ID: id, From: r.From.Email, MessageID: r.MessageIDHeader, Received: at})
	}
	moved, err := b.sortNew(ctx, string(folder.Account), folder.Kind, arrivals)
	if err != nil {
		b.log.Info("blocked senders", "account", string(folder.Account), "code", asSync(err).Code())
	}
	if len(moved) == 0 {
		return ids
	}
	return slices.DeleteFunc(slices.Clone(ids), func(id model.MessageID) bool { return slices.Contains(moved, id) })
}
