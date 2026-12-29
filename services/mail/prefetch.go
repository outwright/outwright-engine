// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"context"
	"errors"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/outwright/outwright-engine/adapters/graph"
	"github.com/outwright/outwright-engine/adapters/imap"
	"github.com/outwright/outwright-engine/adapters/jmap"
	"github.com/outwright/outwright-engine/adapters/retry"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/activity"
	"github.com/outwright/outwright-engine/services/failure"
	"github.com/outwright/outwright-engine/store"
)

// Bodies fetched ahead: after a sync, the bodies of the account's mail in the sync window are
// fetched without being opened, so opening a message needs no wait on the server. The Inbox's
// come first, then Sent's, then the other folders' but Junk, Trash and Drafts; in each, unread
// before read and newest first (store.BodiesToFetch). A body is fetched in turns of the account
// short enough that a command waits little (PrefetchBody). A server asking to wait, a lost
// connection stops the pass for seconds (stopsPass, pauseAhead); a refusal of one
// message leaves that message for the run and goes on. A later pass goes on where one stopped, as
// what is held is never fetched again. Once the bodies held, every account's, come to the owner's
// total, the oldest held of the accounts in step with their servers make room for newer ones
// (store.DropOldestBody), a body opened within openedSpared never. Mail older than the window is
// fetched when it is opened, as before. Whether it runs, on a metered connection too, and its
// limits are the owner's settings (store.FetchAhead), read before each message.

const (
	// prefetchBatch is how many messages are looked up in the store at once: enough for a few
	// sets of FetchAhead.
	prefetchBatch = 20
	// prefetchChunk is the most of a body one turn of the account reads over IMAP.
	prefetchChunk = 1 << 20
	// unfitBackoff is the first pause after a pass found nothing but unfit mail, doubled for each
	// in a row; a pause no longer than it settles nothing (settlePass).
	unfitBackoff = 5 * time.Minute
	// openedSpared is how long a body the owner opened is kept when room is made (to forward it,
	// or read it again, offline).
	openedSpared = 30 * 24 * time.Hour
)

// errBodyTooLarge is a body over the limit it was fetched ahead with, not fetched.
var errBodyTooLarge = errors.New("mail: the body is larger than what is fetched ahead")

// SetMetered is the system's word whether the device's connection is metered (mobile data, a
// hotspot, a connection the system is asked to spare): while it is, bodies are fetched ahead only
// when the owner allows it on one (store.SettingFetchAheadMetered). Once it is not, what waited is
// fetched ahead.
func (c *Coordinator) SetMetered(metered bool) {
	c.mu.Lock()
	was := c.metered
	c.metered = metered
	ids := make([]model.AccountID, 0, len(c.entries))
	for id := range c.entries {
		ids = append(ids, id)
	}
	c.mu.Unlock()
	if was && !metered {
		for _, id := range ids {
			c.prefetchSoon(id)
		}
	}
}

// Metered is whether the system last said the connection is metered.
func (c *Coordinator) Metered() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.metered
}

// prefetchSoon fetches the account's bodies ahead on the coordinator's own run, so neither the
// sync that asked nor a command waits for it; one pass at a time per account, a cue while one
// runs folded into another pass after it, each pass on the account's syncer of the moment. Before
// Start, and while paused, nothing is fetched ahead.
func (c *Coordinator) prefetchSoon(id model.AccountID) {
	c.mu.Lock()
	defer c.mu.Unlock()
	run := c.run
	if run == nil || run.Err() != nil || c.paused {
		return
	}
	if c.prefetching[id] {
		c.prefetchAgain[id] = true
		return
	}
	c.prefetching[id] = true
	// Under c.mu: the goroutine that ends the coordinator takes it last, so this never adds to a
	// WaitGroup already waited out.
	c.wg.Go(func() {
		for {
			if s, ok := c.Syncer(id); ok {
				c.prefetch(run, s)
			}
			c.mu.Lock()
			again := c.prefetchAgain[id] && run.Err() == nil
			delete(c.prefetchAgain, id)
			if !again {
				delete(c.prefetching, id)
			}
			hook := c.afterPrefetch
			c.mu.Unlock()
			if hook != nil {
				hook(id)
			}
			if !again {
				return
			}
		}
	})
}

// aheadNow is the account's settings for fetching ahead, and whether they let it run now.
func (c *Coordinator) aheadNow(ctx context.Context, account model.AccountID) (store.FetchAhead, bool) {
	f, err := c.cfg.Store.FetchAhead(ctx, account)
	if err != nil || !f.On {
		return f, false
	}
	c.mu.Lock()
	metered := c.metered
	c.mu.Unlock()
	return f, !metered || f.OnMetered
}

// prefetch is one pass of fetching the account's bodies ahead, until none is left to fetch, the
// settings say stop, or the server stops it (and then none for a while, pauseAhead). The folder on
// screen comes first; while the account's lists are being synced, only it (aheadCandidates).
// Each folder's turn is one call of FetchAhead, on the board as a piece of its own.
func (c *Coordinator) prefetch(ctx context.Context, s mailSyncer) {
	a := s.Account()
	// Once no room can be made for a body of a date, none older is asked for (floor). leftOut is
	// the folders the server would not open.
	var floor time.Time
	var leftOut []model.FolderID
	// Settled first too: a pass cut off (a phone sent to the background) never reaches its end.
	c.settlePass(ctx, a, s, &time.Time{}, &[]model.FolderID{})
	defer c.settlePass(ctx, a, s, &floor, &leftOut)
	c.mu.Lock()
	until, signIn := c.aheadPaused[a.ID], c.aheadSignIn[a.ID]
	c.mu.Unlock()
	if signIn || c.cfg.Now().Before(until) {
		return
	}
	c.endAheadWait(a.ID)
	if c.allowanceSpent(a.ID, s) {
		return
	}
	// skipped is what this pass left (for want of room, or gone), leftOut the folders the server
	// would not open, and took what it kept (never let go of, nor fetched again, in the same pass).
	skipped := map[model.MessageID]bool{}
	took := &keptBodies{}
	// pieces is the pass's work on the board, one a folder across its batches (so its rate is over
	// the trailing minute and its total the folder's), ended with the pass.
	pieces := map[model.FolderID]*aheadPiece{}
	defer func() {
		for _, p := range pieces {
			p.piece.End(p.reason, p.done, p.bytes)
		}
	}()
	refusals, unfit, serverGone := 0, 0, 0
	// The pass goes on only while the settings and the connection let it, checked between the
	// ranges of a body too.
	goOn := func() bool {
		_, ok := c.aheadNow(ctx, a.ID)
		return ok && ctx.Err() == nil && !c.replaced(a.ID, s)
	}
	// Nobody waits for what is fetched ahead: spaced on a server that asked to wait.
	fetchCtx := retry.Paced(withGoOn(ctx, goOn))
	for ctx.Err() == nil {
		settings, ok := c.aheadNow(ctx, a.ID)
		if !ok {
			// Held off by the owner's settings (off, or a metered network it may not use): on the
			// board as waiting on them while there is mail to fetch, until a pass may go on.
			since := c.cfg.Now().Add(-syncWindow(ctx, c.cfg.Store, a.ID))
			if left, err := c.aheadCandidates(ctx, a.ID, since, settings.MessageMB, nil, 1); err == nil && len(left) > 0 {
				c.waitAheadFor(a.ID, activity.WaitSetting)
			}
			return
		}
		// The window now (the owner may narrow it), raised by what could find no room.
		since := c.cfg.Now().Add(-syncWindow(ctx, c.cfg.Store, a.ID))
		if floor.After(since) {
			since = floor
		}
		// The bodies held, every account's, read again each batch (what was let go of elsewhere
		// meanwhile) and kept up between by every pass and open (bodyBytes).
		if !c.readBodyBytes(ctx) {
			return
		}
		ids, err := c.aheadCandidates(ctx, a.ID, since, settings.MessageMB, leftOut,
			prefetchBatch+min(len(skipped)+c.refusedCount(a.ID), maxLeftAside))
		if err != nil {
			return
		}
		var batch []model.MessageID
		for _, id := range ids {
			if !skipped[id] && !took.has(id) && !c.isRefused(a.ID, id) && len(batch) < prefetchBatch {
				batch = append(batch, id)
			}
		}
		if len(batch) == 0 {
			c.resumeAhead(a.ID)
			return
		}
		// over: the pass ends (the settings, a stop by the server); room is each message's rule and
		// date, as admitted.
		over := false
		type admitted struct {
			rule        *roomRule
			date        time.Time
			total, capB int64
			size        int64
		}
		room := map[model.MessageID]admitted{}
		// reserved is what the messages admitted and not yet told may bring: weighed against the
		// day's allowance before each is admitted (wouldPass), since a set's bytes are counted
		// (spend) only once it is done and told outside the account's turn.
		var reserved int64
		admit := func(id model.MessageID) aheadVerdict {
			// The settings now, and the account's syncer still this one (a replaced one's pass
			// ends, the next goes on the new one; a removed account's ends).
			if settings, ok = c.aheadNow(ctx, a.ID); !ok || ctx.Err() != nil || c.replaced(a.ID, s) {
				over = true
				return aheadStop
			}
			row, err := c.cfg.Store.Message(ctx, id)
			if err != nil {
				skipped[id] = true
				return aheadSkip
			}
			if slices.Contains(leftOut, row.Folder) {
				return aheadSkip
			}
			// The clock now (mail lands while a pass runs); a date ahead of it (a server's clock a
			// little ahead) counts as now.
			now := c.cfg.Now()
			date := row.Date
			if date.After(now) {
				date = now
			}
			if date.Before(since) {
				skipped[id] = true
				return aheadSkip
			}
			total, capBytes := int64(settings.TotalMB)<<20, int64(settings.MessageMB)<<20
			rule := &roomRule{DropRule: store.DropRule{Before: date, Now: now, Accounts: c.roomFrom(a.ID), Spared: now.Add(-openedSpared)}}
			if !c.hasRoom(ctx, rule, took, total, capBytes) {
				skipped[id] = true
				floor = date.Add(time.Nanosecond)
				since = floor
				return aheadSkip
			}
			size := int64(sizeOf(row))
			if c.wouldPass(a.ID, s, reserved+size) {
				over = true
				return aheadStop
			}
			reserved += size
			room[id] = admitted{rule: rule, date: date, total: total, capB: capBytes, size: size}
			return aheadTake
		}
		// piece is the folder's in the run under way.
		var piece *aheadPiece
		reason := "done"
		var told error
		each := func(id model.MessageID, k kept, err error) bool {
			told = err
			adm, ok := room[id]
			if !ok {
				// Told before it was admitted (gone, not this account's): nothing to settle.
				adm = admitted{date: c.cfg.Now()}
			} else {
				reserved -= adm.size
				delete(room, id)
			}
			now := c.cfg.Now()
			var folder *folderRefusal
			switch {
			case err == nil:
				refusals, unfit, serverGone = 0, 0, 0
				if len(k.ids) > 0 {
					c.succeededAhead(a.ID)
				}
			case errors.Is(err, errAheadStopped):
				over = true
				return false
			case errors.Is(err, errBodyTooLarge):
				refusals = 0
				if c.cfg.Store.MarkTooLarge(ctx, id, settings.MessageMB) != nil {
					c.markRefused(a.ID, id)
				}
				return true
			case errors.Is(err, errUnfitAhead):
				if c.cfg.Store.MarkUnfitAhead(ctx, id, now.Add(c.unfitFor(a.ID))) != nil {
					c.markRefused(a.ID, id)
				}
				if unfit++; unfit < refusalsInARow {
					return true
				}
				// A server that gives every message otherwise than whole (sizes it estimates):
				// nothing is downloaded only to be thrown away, for longer each time.
				c.stopAhead(ctx, a, CodeUnfitAhead, nil)
				reason, over = CodeUnfitAhead, true
				return false
			case errors.As(err, &folder):
				if row, rerr := c.cfg.Store.Message(ctx, id); rerr == nil {
					leftOut = append(leftOut, row.Folder)
				}
				return true
			case ctx.Err() == nil && rowGone(err):
				// The row went meanwhile (its sync took it away): nothing to fetch, no refusal.
				skipped[id] = true
				return true
			case ctx.Err() == nil && serverSaysGone(err) && serverGone+1 < goneInARow:
				// Deleted elsewhere meanwhile, by the server's word: no refusal, but a server that
				// says so of every message is stopped all the same.
				serverGone++
				c.markRefused(a.ID, id)
				return true
			case ctx.Err() == nil && !serverSaysGone(err) && !stopsPass(err) && refusals+1 < refusalsInARow:
				refusals++
				c.markRefused(a.ID, id)
				return true
			default:
				// A server that asks to wait, or refuses refusalsInARow messages in a row (one that
				// refuses everything, or throttles without a code), stops the pass for a while.
				if ctx.Err() == nil {
					if !stopsPass(err) {
						c.markRefused(a.ID, id)
					}
					c.stopAhead(ctx, a, asSync(err).Code(), err)
					reason = asSync(err).Code()
				}
				over = true
				return false
			}
			c.keep(ctx, took, k.ids, adm.date)
			c.addBodyBytes(int64(k.bytes))
			if len(k.ids) > 0 {
				// One body fetched, however many folders' twins it filled.
				if piece != nil {
					piece.fetched(int64(k.bytes))
				}
				if c.spend(a.ID, s, int64(k.bytes)) {
					over = true
					return false
				}
			}
			if adm.rule != nil {
				c.makeRoom(ctx, adm.rule, took, adm.total, adm.total)
			}
			// An invitation goes to the calendar at once, before any other pass can let its body go.
			c.takeIntoCalendar(ctx, a, c.inboxInvitations(ctx, k.ids))
			return true
		}
		yield := c.aheadYield(a.ID)
		// A round in which nothing was told, left aside or left out ends the pass: the next would
		// be the same.
		before := len(skipped) + len(leftOut) + c.refusedCount(a.ID)
		toldAny := false
		inner := each
		each = func(id model.MessageID, k kept, err error) bool {
			toldAny = true
			return inner(id, k, err)
		}
		for _, run := range c.byFolder(ctx, batch) {
			if over || ctx.Err() != nil {
				break
			}
			// Each folder is a piece of its own on the board, counting the bodies it kept.
			piece = pieces[run.folder]
			if piece == nil {
				piece = &aheadPiece{piece: c.cfg.Board.Start(a.ID, activity.KindFetchAhead, run.folder)}
				pieces[run.folder] = piece
			}
			reason, told = "done", nil
			left, cerr := c.cfg.Store.CountBodiesToFetchIn(ctx, run.folder, since, c.cfg.Now(), settings.MessageMB)
			if cerr != nil {
				left = len(run.ids)
			}
			piece.total = piece.done + max(left, len(run.ids))
			piece.progress()
			// One folder's run at a time: the others' pieces wait for it, so a count that cannot
			// move is never told as coming in.
			for f, other := range pieces {
				if f != run.folder {
					other.piece.Wait(activity.WaitConnection)
				}
			}
			piece.piece.Resume()
			_, err := s.FetchAhead(withPiece(fetchCtx, piece.piece), run.folder, run.ids, aheadAsk{
				Limit: settings.MessageMB << 20, Yield: yield, Admit: admit, Each: each,
				Turn: c.turnOf(s, piece.piece),
			})
			// What was admitted and never told (its folder refused, the run cut short) brings
			// nothing: it holds back none of the day's allowance.
			for id, adm := range room {
				reserved -= adm.size
				delete(room, id)
			}
			if errors.Is(err, errAheadStopped) {
				// The settings or the syncer changed under it (goOn): the pass ends.
				over = true
			}
			if err != nil && err != told && !over && ctx.Err() == nil && !errors.Is(err, errAheadStopped) &&
				!c.replaced(a.ID, s) && stopsPass(err) {
				// A failure no message was told of (the connection, the store): the pass waits.
				c.stopAhead(ctx, a, asSync(err).Code(), err)
				reason, over = asSync(err).Code(), true
			}
			if ctx.Err() != nil {
				reason = "stopped"
			}
			piece.reason = reason
			if closed(yield) {
				// Other work goes first: the next batch is chosen again.
				break
			}
		}
		if over || !toldAny && !closed(yield) && len(skipped)+len(leftOut)+c.refusedCount(a.ID) == before {
			return
		}
	}
}

// settlePass settles, once a pass ends, the account's messages waiting to be searchable
// (settleWaiting): those it would not fetch, by the window raised to floor; every one when fetching
// ahead is held off (the owner's settings, or a pause longer than a server's asking to wait: the
// day's allowance, mail that does not hold together). A pass cut off (the engine stopping, the
// account changed) or a server asking to wait settles nothing: what waits is still on its way.
func (c *Coordinator) settlePass(ctx context.Context, a model.Account, s mailSyncer, floor *time.Time, leftOut *[]model.FolderID) {
	if ctx.Err() != nil || c.replaced(a.ID, s) {
		return
	}
	now := c.cfg.Now()
	c.mu.Lock()
	until := c.aheadPaused[a.ID]
	c.mu.Unlock()
	paused := until.After(now)
	if paused && until.Sub(now) <= unfitBackoff {
		return
	}
	settings, ok := c.aheadNow(ctx, a.ID)
	since := now.Add(-syncWindow(ctx, c.cfg.Store, a.ID))
	if floor.After(since) {
		since = *floor
	}
	c.settleWaiting(ctx, a, store.WaitingRule{Since: since, Now: now, CapMB: settings.MessageMB, All: !ok || paused,
		Refused: c.refusedIDs(a.ID), LeftOut: *leftOut})
}

// refusedIDs is the account's messages whose bodies the server refused, for as long as they are
// kept as refused.
func (c *Coordinator) refusedIDs(id model.AccountID) []model.MessageID {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.cfg.Now()
	var out []model.MessageID
	for m, until := range c.refused[id] {
		if now.Before(until) {
			out = append(out, m)
		}
	}
	return out
}

// aheadPiece is a folder's fetching ahead on the board through a pass: what it kept, of a total
// that is what it kept and what is left in the folder.
type aheadPiece struct {
	piece       *activity.Piece
	done, total int
	bytes       int64
	reason      string
}

func (p *aheadPiece) fetched(bytes int64) {
	p.done++
	p.bytes += bytes
	p.total = max(p.total, p.done)
	p.progress()
}

func (p *aheadPiece) progress() { p.piece.Progress(p.done, p.total) }

// folderRun is a batch's messages of one folder, in the batch's order.
type folderRun struct {
	folder model.FolderID
	ids    []model.MessageID
}

// byFolder cuts batch into runs of one folder each, in the order the folders first come; a message
// whose row cannot be read goes with the run before it (FetchAhead tells it).
func (c *Coordinator) byFolder(ctx context.Context, batch []model.MessageID) []folderRun {
	var out []folderRun
	at := map[model.FolderID]int{}
	for _, id := range batch {
		f := model.FolderID(0)
		if row, err := c.cfg.Store.Message(ctx, id); err == nil {
			f = row.Folder
		} else if len(out) > 0 {
			f = out[len(out)-1].folder
		}
		i, ok := at[f]
		if !ok {
			i = len(out)
			at[f] = i
			out = append(out, folderRun{folder: f})
		}
		out[i].ids = append(out[i].ids, id)
	}
	return out
}

// aheadCandidates is the account's next messages to fetch ahead: the folder on screen's first
// (whatever its mode), then the order of store.BodiesToFetch; while the account's lists are being
// synced, the folder on screen's alone (the Inbox when none is), so every list comes before
// other folders' bodies.
func (c *Coordinator) aheadCandidates(ctx context.Context, id model.AccountID, since time.Time, capMB int,
	leftOut []model.FolderID, limit int) ([]model.MessageID, error) {
	now := c.cfg.Now()
	screen, listing := c.screenFolder(ctx, id)
	var out []model.MessageID
	if screen != 0 && !slices.Contains(leftOut, screen) {
		if mode, err := c.cfg.Store.FolderSyncMode(ctx, screen); err == nil && mode != store.ModeNone {
			ids, err := c.cfg.Store.BodiesToFetchIn(ctx, screen, since, now, capMB, limit)
			if err != nil {
				return nil, err
			}
			out = ids
		}
	}
	if listing || len(out) >= limit {
		return out, nil
	}
	rest, err := c.cfg.Store.BodiesToFetch(ctx, id, since, now, capMB, leftOut, limit)
	if err != nil {
		return nil, err
	}
	for _, m := range rest {
		if !slices.Contains(out, m) {
			out = append(out, m)
		}
	}
	return out, nil
}

// maxLeftAside bounds how many messages left aside a batch's lookup reaches past.
const maxLeftAside = 1000

// keptBodies is what a pass kept, newest first: a drop for a message of a date reaches only those
// dated before it.
type keptBodies struct {
	ids   map[model.MessageID]bool
	dated []datedID
}

type datedID struct {
	id   model.MessageID
	date time.Time
}

func (k *keptBodies) has(id model.MessageID) bool { return k.ids[id] }

func (k *keptBodies) add(id model.MessageID, date time.Time) {
	if k.ids == nil {
		k.ids = map[model.MessageID]bool{}
	}
	if k.ids[id] {
		return
	}
	k.ids[id] = true
	// Newest first, the order a pass keeps them in, and after those of the same date: each lands
	// at the end.
	i := sort.Search(len(k.dated), func(i int) bool { return k.dated[i].date.Before(date) })
	k.dated = slices.Insert(k.dated, i, datedID{id, date})
}

// before is what was kept dated before date.
func (k *keptBodies) before(date time.Time) []model.MessageID {
	i := sort.Search(len(k.dated), func(i int) bool { return k.dated[i].date.Before(date) })
	out := make([]model.MessageID, 0, len(k.dated)-i)
	for _, d := range k.dated[i:] {
		out = append(out, d.id)
	}
	return out
}

// keep keeps the bodies a fetch kept in the pass's: the message by its date, each twin by its own.
func (c *Coordinator) keep(ctx context.Context, kept *keptBodies, ids []model.MessageID, date time.Time) {
	for i, id := range ids {
		d := date
		if i > 0 {
			if row, err := c.cfg.Store.Message(ctx, id); err == nil {
				d = row.Date
			}
		}
		kept.add(id, d)
	}
}

// errAheadStopped is a body not fetched ahead because fetching ahead may not go on now (the owner
// turned it off, the connection turned metered, the pass was replaced).
var errAheadStopped = errors.New("mail: fetching ahead stopped")

// goOnKey is the context key under which a pass says whether it may go on (withGoOn).
type goOnKey struct{}

// withGoOn is ctx with goOn, asked between the ranges of a body fetched ahead.
func withGoOn(ctx context.Context, goOn func() bool) context.Context {
	return context.WithValue(ctx, goOnKey{}, goOn)
}

// mayGoOn is whether the pass that ctx is of may go on.
func mayGoOn(ctx context.Context) bool {
	goOn, ok := ctx.Value(goOnKey{}).(func() bool)
	return !ok || goOn()
}

// goneInARow is how many messages a server may say in a row are not there before a pass stops.
const goneInARow = 20

// How long a message whose server gave it otherwise than whole is not fetched ahead: a day, and
// once the account paused for it, unfitLonger, twice as long for each pause after, up to
// unfitLongest.
const (
	unfitFirst   = 24 * time.Hour
	unfitLonger  = 7 * 24 * time.Hour
	unfitLongest = 30 * 24 * time.Hour
	// pauseLongest is the longest an account's fetching ahead pauses for, its waits doubling with
	// each pause for unfit mail.
	pauseLongest = 24 * time.Hour
)

// unfitFor is how long the account's unfit mail is not fetched ahead now.
func (c *Coordinator) unfitFor(id model.AccountID) time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := c.unfitPauses[id]
	if n == 0 {
		return unfitFirst
	}
	return min(unfitLonger<<min(n-1, 8), unfitLongest)
}

// AreaFetchAhead is the journal's area for fetching ahead (SyncJournal), and CodeUnfitAhead its
// code for a server that gives messages otherwise than whole.
const (
	AreaFetchAhead = "fetch_ahead"
	CodeUnfitAhead = "unfit"
)

// stopAhead pauses fetching ahead the account's bodies for as long as err's server asked, else
// a few seconds (pauseAhead), logs it by code, and notes it in the journal, where the diagnostics show it.
func (c *Coordinator) stopAhead(ctx context.Context, a model.Account, code string, err error) {
	c.log.Info("bodies ahead", "account", string(a.ID), "code", code)
	if err != nil && stateOf(asSync(err)) == StateSignInNeeded {
		// Signing in again and again with what the server refused can get the account or the
		// address blocked: a sync that signs in starts fetching ahead again (outcome).
		if c.holdForSignIn(a.ID) && c.cfg.SyncJournal != nil && ctx.Err() == nil {
			c.forgetAheadNoted(a.ID)
			c.cfg.SyncJournal.NoteSync(a.ID, AreaFetchAhead, code, model.FailureSignIn)
		}
		return
	}
	if c.pauseAhead(a.ID, code == CodeUnfitAhead) && c.cfg.SyncJournal != nil && ctx.Err() == nil {
		c.forgetAheadNoted(a.ID)
		c.cfg.SyncJournal.NoteSync(a.ID, AreaFetchAhead, code, aheadClass(err))
	}
}

// aheadClass is how a stop of fetching ahead stands: its failure's class, or refused for a server
// that gives messages otherwise than whole (no failure of a call).
func aheadClass(err error) model.FailureClass {
	if err == nil {
		return model.FailureRefused
	}
	return failure.Of(err)
}

// forgetAheadNoted has the next pass that goes through noted again: a failure was just noted.
func (c *Coordinator) forgetAheadNoted(id model.AccountID) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.aheadNoted, id)
}

// rowGone is a message whose row went meanwhile (its sync took it away).
func rowGone(err error) bool {
	var se *SyncError
	return errors.As(err, &se) && se.Kind == KindStore && (se.Detail == DetailNoSuchMessage || se.Detail == DetailNotOnServer)
}

// serverSaysGone is a message the server says is not there: deleted or moved elsewhere meanwhile,
// or a server that answers nothing (an IMAP FETCH answered OK with nothing, a Graph 404, a JMAP blob
// download 404).
func serverSaysGone(err error) bool {
	var se *SyncError
	if !errors.As(err, &se) {
		return false
	}
	switch se.Kind {
	case KindIMAP:
		return errors.Is(se.Err, imap.ErrMessageGone)
	case KindGraph:
		return errors.Is(se.Err, graph.ErrNotFound)
	case KindJMAP:
		return errors.Is(se.Err, jmap.ErrNotFound)
	}
	return false
}

// readBodyBytes reads what the bodies held come to from the store into bodyBytes; false when the
// store cannot say. No drop is between its commit and its count while the read runs (countMu).
// What was added while it ran is kept on top: a body kept before the read and counted after is
// then counted twice, an overcount the next batch's read puts right.
func (c *Coordinator) readBodyBytes(ctx context.Context) bool {
	c.countMu.Lock()
	defer c.countMu.Unlock()
	c.mu.Lock()
	before := c.bodyBytesAdded
	c.mu.Unlock()
	n, err := c.cfg.Store.BodyBytes(ctx)
	if err != nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.bodyBytes = n + max(0, c.bodyBytesAdded-before)
	c.bodyBytesAdds, c.bodyBytesDeleted = 0, false
	return true
}

// roomRule is a DropRule as a pass fills it in once it is needed: what it kept before the date,
// and what the bodies spared for being opened come to (sparedBytes, kept up as they go), for the
// total it was filled in for.
type roomRule struct {
	store.DropRule
	filledFor   int64
	filled      bool
	sparedBytes int64
}

// hasRoom is whether a body may be fetched under r: the bodies held are under total, or room can
// be made. At the total the count is read again from the store when it may have gone stale (a
// delete told, or rereadEvery fetches since the last read), not for every candidate. Past the
// total by more than a whole cap, room for one message is made first: older bodies go until a
// cap's worth is freed (the last of them may take it past a cap) or held is back within a cap of
// the total. Then a body is fetched only where room can be made after it
// (a swap of older bodies for newer); one that could only add to what is held is not.
func (c *Coordinator) hasRoom(ctx context.Context, r *roomRule, kept *keptBodies, total, capBytes int64) bool {
	if c.heldBytes() < total {
		return true
	}
	if c.bodyBytesStale() && c.readBodyBytes(ctx) && c.heldBytes() < total {
		return true
	}
	c.fillRule(ctx, r, kept, total)
	if c.heldBytes() > total+capBytes {
		freed := c.dropFor(ctx, r, func(freed int64) bool { return freed < capBytes && c.heldBytes() > total+capBytes })
		if c.heldBytes() <= total+capBytes || freed >= capBytes {
			return true
		}
	}
	can, err := c.cfg.Store.CanDrop(ctx, r.DropRule)
	return err == nil && can
}

// fillRule fills in r what the pass kept before its date (each time: a fetch keeps more, twins
// among them), and, once for the total, whether bodies spared for being opened come to total
// alone.
func (c *Coordinator) fillRule(ctx context.Context, r *roomRule, kept *keptBodies, total int64) {
	r.Except = kept.before(r.Before)
	if r.filled && r.filledFor == total {
		return
	}
	if n, err := c.cfg.Store.SparedBytes(ctx, r.Spared); err == nil {
		r.sparedBytes = n
	}
	r.SparedFull = r.sparedBytes >= total
	r.filled, r.filledFor = true, total
}

// dropFor drops the bodies r lets go of while more (given what was freed so far) is wanted; what
// it freed. A body spared for being opened goes only while those spared alone come to the total
// r was filled in for. Each drop and its count are one step for a read of the count (countMu).
func (c *Coordinator) dropFor(ctx context.Context, r *roomRule, more func(freed int64) bool) int64 {
	var freed int64
	for more(freed) {
		c.countMu.RLock()
		d, dropped, err := c.cfg.Store.DropOldestBody(ctx, r.DropRule)
		if err == nil && dropped {
			c.addBodyBytes(-d.Bytes)
		}
		c.countMu.RUnlock()
		if err != nil || !dropped {
			return freed
		}
		freed += d.Bytes
		if d.Spared {
			// Read again (an index range): another pass may let spared bodies go meanwhile.
			if n, err := c.cfg.Store.SparedBytes(ctx, r.Spared); err == nil {
				r.sparedBytes = n
			} else {
				r.sparedBytes -= d.Bytes
			}
			r.SparedFull = r.sparedBytes >= r.filledFor
		}
	}
	return freed
}

// refusalsInARow is how many messages refused one after another stop a pass, as a throttle does.
const refusalsInARow = 3

// refusedFor is how long a message whose body was refused is not asked for again.
const refusedFor = time.Hour

// readBodyBytes, addBodyBytes and heldBytes keep what the bodies held come to, every account's, in
// step across passes that run at once: read from the store at each pass, and kept up by what each
// pass and each open adds and drops.
func (c *Coordinator) addBodyBytes(n int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.bodyBytes += n
	c.bodyBytesAdds++
	if n > 0 {
		c.bodyBytesAdded += n
	}
}

// bodyBytesStale is whether bodyBytes may be off: mail was taken away since it was read, or
// rereadEvery bodies were added.
func (c *Coordinator) bodyBytesStale() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.bodyBytesDeleted || c.bodyBytesAdds >= rereadEvery
}

// rereadEvery is how many bodies added between reads of what the bodies held come to.
const rereadEvery = 20

func (c *Coordinator) heldBytes() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.bodyBytes
}

// replaced is whether the account has another syncer than s now, or, while running, none.
func (c *Coordinator) replaced(id model.AccountID, s mailSyncer) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[id]
	return !ok && c.run != nil || ok && e.syncer != s
}

// synced is whether the account is one the coordinator keeps, with c.mu held: what is kept of a
// pass (a wait, a refusal) is kept only for it (a coordinator not running keeps for any).
func (c *Coordinator) synced(id model.AccountID) bool {
	_, ok := c.entries[id]
	return ok || c.run == nil
}

// holdForSignIn keeps the account from fetching ahead until a sync of it goes through (outcome),
// with no timer to try again; false for an account no longer kept.
func (c *Coordinator) holdForSignIn(id model.AccountID) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.synced(id) {
		return false
	}
	c.aheadSignIn[id] = true
	return true
}

// pauseAhead keeps the account from fetching ahead for the shared backoff (adapters/retry: 1 s
// doubling to 30 s, jittered, started over by a body fetched; a server asking to wait is waited out
// by the protocol clients themselves), or for unfit mail from unfitBackoff, doubled up to
// pauseLongest, and starts it again by itself once the pause is over; false for an account no
// longer kept.
func (c *Coordinator) pauseAhead(id model.AccountID, unfit bool) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.synced(id) {
		return false
	}
	var wait time.Duration
	switch {
	case unfit:
		// Each pause for unfit mail twice as long as the one before, and the marks longer.
		wait = min(unfitBackoff<<min(c.unfitPauses[id], 16), pauseLongest)
		c.unfitPauses[id]++
	default:
		wait = c.aheadBackoff.Busy("", string(id), "fetch ahead", "", 0)
	}
	c.aheadPaused[id] = c.cfg.Now().Add(wait)
	if stop := c.aheadRestart[id]; stop != nil {
		stop()
	}
	c.aheadRestart[id] = c.afterAhead(wait, func() {
		c.mu.Lock()
		delete(c.aheadRestart, id)
		c.mu.Unlock()
		c.prefetchSoon(id)
	})
	return true
}

// turnOf is the server's turn for s's fetching ahead (aheadAsk.Turn), piece told as waiting while
// another account on the server has it.
func (c *Coordinator) turnOf(s mailSyncer, piece *activity.Piece) func(context.Context) (func(), bool) {
	key := aheadServer(s)
	return func(ctx context.Context) (func(), bool) {
		return c.serverTurn(ctx, key, piece)
	}
}

// serverTurn waits for the server's turn at fetching ahead, one account per server at a time, so a
// server several accounts share is never asked by them all at once; ok is false when ctx ended
// first. piece is told as waiting while the turn is another's; end gives the turn to the next.
func (c *Coordinator) serverTurn(ctx context.Context, key string, piece *activity.Piece) (end func(), ok bool) {
	c.mu.Lock()
	turn := c.aheadTurns[key]
	if turn == nil {
		turn = make(chan struct{}, 1)
		c.aheadTurns[key] = turn
	}
	c.mu.Unlock()
	give := func() { <-turn }
	select {
	case turn <- struct{}{}:
		return give, true
	default:
	}
	if piece != nil {
		piece.Wait(activity.WaitConnection)
		defer piece.Resume()
	}
	select {
	case turn <- struct{}{}:
		return give, true
	case <-ctx.Done():
		return nil, false
	}
}

// aheadServer is the server s's mail is fetched ahead from, by its host (JMAP is asked on the IMAP
// host). Graph throttles each mailbox apart, so a Graph account, or one naming no host, is a
// server of its own.
func aheadServer(s mailSyncer) string {
	a := s.Account()
	if _, graph := s.(*GraphSyncer); graph {
		return aheadOwnServer(a.ID)
	}
	if host := strings.TrimSuffix(strings.ToLower(a.IMAP.Host), "."); host != "" {
		return host
	}
	return aheadOwnServer(a.ID)
}

// aheadOwnServer is the turn of an account that shares its server with no other.
func aheadOwnServer(id model.AccountID) string { return "account " + string(id) }

// afterAhead runs f once d is over (Config.aheadTimer, else time.AfterFunc), and answers its stop.
func (c *Coordinator) afterAhead(d time.Duration, f func()) (stop func() bool) {
	if c.cfg.aheadTimer != nil {
		return c.cfg.aheadTimer(d, f)
	}
	return time.AfterFunc(d, f).Stop
}

// roomFrom is the accounts whose bodies may make room for the account's: itself (its sync just
// reached its server) and every other whose last sync did. One that cannot reach its server may
// hold the only copy of what it has.
func (c *Coordinator) roomFrom(id model.AccountID) []model.AccountID {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := []model.AccountID{id}
	for other := range c.entries {
		if other != id && c.settled[other] == StateSynced && c.lastErrors[other] == nil {
			out = append(out, other)
		}
	}
	slices.Sort(out)
	return out
}

// succeededAhead is a body fetched ahead: the account's pauses, for unfit mail or a server's stops,
// start over.
func (c *Coordinator) succeededAhead(id model.AccountID) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.unfitPauses, id)
	c.aheadBackoff.Answered(string(id))
}

// resumeAhead ends the account's wait after a stop: a pass went through, and the journal says so,
// after a stop and once a run besides (a failure an earlier run noted is kept in the journal, and
// a relaunch keeps no pause to end).
func (c *Coordinator) resumeAhead(id model.AccountID) {
	c.mu.Lock()
	_, was := c.aheadPaused[id]
	delete(c.aheadPaused, id)
	noted := c.aheadNoted[id]
	c.aheadNoted[id] = true
	c.mu.Unlock()
	if (was || !noted) && c.cfg.SyncJournal != nil {
		c.cfg.SyncJournal.NoteSync(id, AreaFetchAhead, "", model.FailureNone)
	}
}

// makeRoom drops the bodies held that r lets go of while the bodies held come to more than until
// (read again first when the count may be stale), spared ones judged against total. What cannot go
// stays: the total is then passed by the body just kept.
func (c *Coordinator) makeRoom(ctx context.Context, r *roomRule, kept *keptBodies, until, total int64) {
	if c.bodyBytesStale() && !c.readBodyBytes(ctx) {
		return
	}
	if c.heldBytes() <= until {
		return
	}
	c.fillRule(ctx, r, kept, total)
	c.dropFor(ctx, r, func(int64) bool { return c.heldBytes() > until })
}

// inboxInvitations are the Inbox's invitations among ids, as their bodies say: the ones the
// calendar's intake takes unopened (any other is taken once it is read).
func (c *Coordinator) inboxInvitations(ctx context.Context, ids []model.MessageID) []model.MessageID {
	var out []model.MessageID
	for _, id := range ids {
		row, err := c.cfg.Store.Message(ctx, id)
		if err != nil || !row.IsInvitation {
			continue
		}
		if f, err := c.cfg.Store.Folder(ctx, row.Folder); err == nil && f.Kind == model.FolderInbox {
			out = append(out, id)
		}
	}
	return out
}

// takeIntoCalendar hands the invitations whose bodies just came to the calendar's intake.
func (c *Coordinator) takeIntoCalendar(ctx context.Context, a model.Account, ids []model.MessageID) {
	if len(ids) > 0 && c.cfg.Companion != nil && ctx.Err() == nil && c.cfg.Companion.Fetched(ctx, a, ids) {
		c.calendarsBehind(ctx, a)
	}
}

// listFacts is what the list shows of a message that its body may change.
type listFacts struct {
	subject, preview                             string
	attachment, invitation, protected, decrypted bool
}

func shown(r model.MessageRow) listFacts {
	return listFacts{r.Subject, r.Preview, r.HasAttachment, r.IsInvitation, r.IsProtected, r.IsDecrypted}
}

// throttleCodes are the IMAP response codes (RFC 5530, and Gmail's ALERT for its bandwidth limit)
// that refuse the account for now, not the message.
var throttleCodes = []string{"LIMIT", "OVERQUOTA", "UNAVAILABLE", "INUSE", "ALERT", "CONTACTADMIN"}

// stopsPass is whether a failure to fetch one message's body stops fetching ahead the account's:
// the server asking to wait (IMAP UNAVAILABLE, a NO with a code of throttleCodes; Graph 429 and
// 503), the connection lost or not to be had, a sign-in, the mailbox refused, the store failing.
// Anything else is a refusal of that message alone: gone from the server, a NO or BAD of its own
// (Gmail's "could not be FETCHed", Dovecot's SERVERBUG), another part answered, Graph's 404, any
// other 4xx or 5xx for its MIME.
func stopsPass(err error) bool {
	var se *SyncError
	if !errors.As(err, &se) {
		return true
	}
	switch se.Kind {
	case KindStore:
		return se.Detail != DetailNoSuchMessage && se.Detail != DetailNotOnServer
	case KindIMAP:
		var ie *imap.Error
		if !errors.As(se.Err, &ie) {
			return true
		}
		switch ie.Kind {
		case imap.KindNo, imap.KindBad:
			return slices.Contains(throttleCodes, ie.Code)
		}
		return true
	case KindGraph:
		if se.Detail != "" {
			return true
		}
		var ge *graph.Error
		if !errors.As(se.Err, &ge) {
			return true
		}
		switch ge.Kind {
		case graph.KindNotFound, graph.KindStatus, graph.KindMalformed, graph.KindConflict, graph.KindTooLarge:
			return false
		}
		return true
	}
	return true
}

// isRefused is whether the message's body was refused within refusedFor.
func (c *Coordinator) isRefused(id model.AccountID, message model.MessageID) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	until, ok := c.refused[id][message]
	return ok && c.cfg.Now().Before(until)
}

// refusedCount is how many of the account's messages are kept as refused.
func (c *Coordinator) refusedCount(id model.AccountID) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.refused[id])
}

// markRefused keeps that the message's body was refused: not asked for again for refusedFor. What
// was kept past its time goes.
func (c *Coordinator) markRefused(id model.AccountID, message model.MessageID) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.synced(id) {
		return
	}
	now := c.cfg.Now()
	if c.refused[id] == nil {
		c.refused[id] = map[model.MessageID]time.Time{}
	}
	maps.DeleteFunc(c.refused[id], func(_ model.MessageID, until time.Time) bool { return !now.Before(until) })
	c.refused[id][message] = now.Add(refusedFor)
}
