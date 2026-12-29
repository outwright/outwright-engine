// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/activity"
	"github.com/outwright/outwright-engine/store"
)

// The folder on screen, the folders' sync modes and the watch set. A folder kept up to date
// (store.ModeKept) is synced in the loop and its bodies fetched ahead; one synced when opened
// (ModeOnOpen) is synced when the owner lists it, and again every WatchInterval while it is the
// folder on screen; one not synced (ModeNone) never is. Besides the Inbox, which is watched by
// IDLE, the folders whose new mail the owner is told of (store.AlertFolders) are polled every
// WatchInterval, or watched beside the Inbox where the server offers NOTIFY (notify.go).

// WatchInterval is how often the watch set's folders other than the Inbox are polled, and a
// folder synced when opened is synced again while it is shown: a few minutes, so an alert is late
// by at most that much where the server cannot watch several folders at once.
const WatchInterval = 3 * time.Minute

// gmailAheadAllowance is the most bytes a day fetching ahead takes from a Gmail account: Gmail
// lets IMAP download 2,500 MB a day per account (its bandwidth limits) across every client, so
// fetching ahead keeps to well under half of it and the owner's opens and other devices keep the
// rest.
const gmailAheadAllowance int64 = 1 << 30

// allowanced is a syncer whose server allows fetching ahead only so much a day.
type allowanced interface {
	// aheadAllowance is the bytes a day fetching ahead may take, 0 for no limit.
	aheadAllowance() int64
}

// aheadAllowance is Gmail's daily allowance for a Gmail account, else none.
func (s *Syncer) aheadAllowance() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.gmail {
		return gmailAheadAllowance
	}
	return 0
}

// daySpent is what fetching ahead took from an account on one day; kept is how much of it the
// store holds.
type daySpent struct {
	day         time.Time
	bytes, kept int64
}

// aheadSpentStep is how much fetching ahead takes between two writes of what it spent today: a
// restart forgets at most this much of the day's allowance (a sixteenth of Gmail's), and a write a
// body is spared.
const aheadSpentStep = 64 << 20

// storeTime is the longest a read or write of the store may take where no caller's context
// reaches.
const storeTime = 10 * time.Second

// loadSpent reads what fetching ahead took of the account's allowance today from the store, the
// first time it is asked in this engine.
func (c *Coordinator) loadSpent(id model.AccountID) {
	c.mu.Lock()
	_, known := c.aheadSpent[id]
	c.mu.Unlock()
	if known {
		return
	}
	var spent daySpent
	ctx, cancel := context.WithTimeout(context.Background(), storeTime)
	defer cancel()
	if v, ok, err := c.cfg.Store.AccountSetting(ctx, id, store.SettingAheadSpent); err == nil && ok {
		var rec string
		if json.Unmarshal([]byte(v), &rec) == nil {
			if dayText, bytesText, ok := strings.Cut(rec, " "); ok {
				day, derr := time.Parse(time.DateOnly, dayText)
				n, nerr := strconv.ParseInt(bytesText, 10, 64)
				if derr == nil && nerr == nil && n > 0 {
					spent = daySpent{day: day, bytes: n, kept: n}
				}
			}
		}
	}
	c.mu.Lock()
	if _, known := c.aheadSpent[id]; !known {
		c.aheadSpent[id] = spent
	}
	c.mu.Unlock()
}

// keepSpent writes what fetching ahead took today to the store.
func (c *Coordinator) keepSpent(id model.AccountID, spent daySpent) {
	b, err := json.Marshal(spent.day.Format(time.DateOnly) + " " + strconv.FormatInt(spent.bytes, 10))
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), storeTime)
	defer cancel()
	if err := c.cfg.Store.SetAccountSetting(ctx, id, store.SettingAheadSpent, string(b)); err != nil {
		c.log.Warn("bodies ahead", "account", string(id), "code", "allowance_not_kept")
	}
}

// Show is the owner listing folder (mail.list): it becomes its account's folder on screen, whose
// bodies are fetched ahead first; a folder synced when opened is synced now (and again while it
// is shown), one kept in step in the background is synced when it is opened (the Inbox aside: it
// is watched, its mail comes at once), one not synced never.
func (c *Coordinator) Show(ctx context.Context, folder model.FolderID) {
	f, err := c.cfg.Store.Folder(ctx, folder)
	if err != nil {
		return
	}
	mode, err := c.cfg.Store.FolderSyncMode(ctx, folder)
	if err != nil {
		return
	}
	c.mu.Lock()
	prev, had := c.shown[f.Account]
	c.shown[f.Account] = folder
	if prev != folder || !had {
		// What fetching ahead does now gives way at its next set, so the folder on screen comes first.
		if ch, ok := c.yields[f.Account]; ok {
			close(ch)
			delete(c.yields, f.Account)
		}
	}
	opened := prev != folder || !had
	due := opened || !c.cfg.Now().Before(c.shownSynced[f.Account].Add(c.cfg.WatchInterval))
	run := c.run
	c.mu.Unlock()
	if mode == store.ModeNone || run == nil || run.Err() != nil {
		return
	}
	if mode == store.ModeOnOpen && due || mode == store.ModeKept && opened && f.Kind != model.FolderInbox {
		c.syncSoon(run, f, opened)
		return
	}
	c.prefetchSoon(f.Account)
}

// syncSoon syncs f on the coordinator's run, so the list that asked does not wait for it, as the
// owner's (model.ShownSync: a connection of the owner's, and the account's turn before the
// background's); its piece on the board is told as opened when the owner's opening of f started
// it, and not when f stayed on screen and was due again.
func (c *Coordinator) syncSoon(run context.Context, f model.Folder, opened bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.run != run || run.Err() != nil {
		return
	}
	c.shownSynced[f.Account] = c.cfg.Now()
	c.wg.Go(func() {
		s, ok := c.Syncer(f.Account)
		if !ok {
			return
		}
		t := c.begin(run, f.Account)
		shown := model.ShownSync(run)
		c.end(shown, t, c.syncFolderOn(shown, f.Account, s, f, c.piece(f, opened)))
	})
}

// piece puts a sync of f on the board, told as opened when the owner's opening of it started it.
func (c *Coordinator) piece(f model.Folder, opened bool) *activity.Piece {
	if opened {
		return c.cfg.Board.StartOpened(f.Account, f.ID)
	}
	return c.cfg.Board.Start(f.Account, activity.KindSync, f.ID)
}

// screenFolder is the account's folder on screen (the Inbox while its lists are synced and none
// was shown, else 0), and whether its lists are being synced.
func (c *Coordinator) screenFolder(ctx context.Context, id model.AccountID) (model.FolderID, bool) {
	c.mu.Lock()
	f, ok := c.shown[id]
	listing := c.listing[id] > 0
	c.mu.Unlock()
	if ok {
		return f, listing
	}
	if listing {
		if inbox, held, err := heldInbox(ctx, c.cfg.Store, id); err == nil && held {
			return inbox.ID, true
		}
	}
	return 0, listing
}

// aheadYield is closed when other work takes fetching ahead's place in the account (another
// folder on screen).
func (c *Coordinator) aheadYield(id model.AccountID) <-chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	ch, ok := c.yields[id]
	if !ok {
		ch = make(chan struct{})
		c.yields[id] = ch
	}
	return ch
}

// closed is whether ch is closed.
func closed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// spend counts n bytes fetched ahead against the account's daily allowance; true once it is spent,
// fetching ahead then paused until the next day, on the board as waiting.
func (c *Coordinator) spend(id model.AccountID, s mailSyncer, n int64) bool {
	a, ok := s.(allowanced)
	if !ok {
		return false
	}
	allowance := a.aheadAllowance()
	if allowance <= 0 {
		return false
	}
	c.loadSpent(id)
	now := c.cfg.Now().UTC()
	day := now.Truncate(24 * time.Hour)
	c.mu.Lock()
	spent := c.aheadSpent[id]
	if !spent.day.Equal(day) {
		spent = daySpent{day: day}
	}
	spent.bytes += n
	keep := n > 0 && spent.bytes-spent.kept >= aheadSpentStep
	over := spent.bytes >= allowance && c.synced(id)
	if over {
		c.aheadPaused[id] = day.Add(24 * time.Hour)
		keep = keep || n > 0
	}
	if keep {
		spent.kept = spent.bytes
	}
	c.aheadSpent[id] = spent
	c.mu.Unlock()
	if keep {
		c.keepSpent(id, spent)
	}
	if over {
		c.log.Info("bodies ahead", "account", string(id), "code", "allowance")
		c.waitAhead(id)
	}
	return over
}

// wouldPass is whether n bytes more (what a set admitted so far may bring) would pass the account's
// allowance for today: then fetching ahead is paused until the next day, as when it is spent, so a
// set never takes the account past it (its bytes are counted, spend, only once the set is done).
func (c *Coordinator) wouldPass(id model.AccountID, s mailSyncer, n int64) bool {
	a, ok := s.(allowanced)
	if !ok {
		return false
	}
	allowance := a.aheadAllowance()
	if allowance <= 0 {
		return false
	}
	c.loadSpent(id)
	day := c.cfg.Now().UTC().Truncate(24 * time.Hour)
	c.mu.Lock()
	spent := c.aheadSpent[id]
	if !spent.day.Equal(day) {
		spent = daySpent{day: day}
	}
	over := spent.bytes+n > allowance && c.synced(id)
	if over {
		c.aheadPaused[id] = day.Add(24 * time.Hour)
	}
	c.mu.Unlock()
	if over {
		c.log.Info("bodies ahead", "account", string(id), "code", "allowance")
		c.waitAhead(id)
	}
	return over
}

// allowanceSpent is whether the account's allowance for today is spent (spend of nothing).
func (c *Coordinator) allowanceSpent(id model.AccountID, s mailSyncer) bool {
	return c.spend(id, s, 0)
}

// waitAhead puts the account's fetching ahead on the board as waiting (backoff) until its pause
// ends.
func (c *Coordinator) waitAhead(id model.AccountID) { c.waitAheadFor(id, activity.WaitBackoff) }

// waitAheadFor puts the account's fetching ahead on the board as waiting on w until the next pass
// begins (endAheadWait).
func (c *Coordinator) waitAheadFor(id model.AccountID, w activity.Wait) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if p := c.aheadWaits[id]; p != nil {
		p.Wait(w)
		return
	}
	p := c.cfg.Board.Start(id, activity.KindFetchAhead, 0)
	p.Wait(w)
	c.aheadWaits[id] = p
}

// endAheadWait takes the account's waiting fetching ahead off the board: its pause is over.
func (c *Coordinator) endAheadWait(id model.AccountID) {
	c.mu.Lock()
	p := c.aheadWaits[id]
	delete(c.aheadWaits, id)
	c.mu.Unlock()
	if p != nil {
		p.End("done", 0, 0)
	}
}

// watchSet polls, every WatchInterval until ctx ends, each account's folders in the watch set
// besides the Inbox (but those NOTIFY watches now), and the folder on screen when it is one synced
// when opened.
func (c *Coordinator) watchSet(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-c.after(PaceWatch, c.cfg.WatchInterval):
		}
		for id, s := range c.current(ctx) {
			var folders []model.FolderID
			if alerts, err := c.cfg.Store.AlertFolders(ctx, id); err == nil {
				folders = alerts
			}
			c.mu.Lock()
			shown, ok := c.shown[id]
			c.mu.Unlock()
			if ok {
				if mode, err := c.cfg.Store.FolderSyncMode(ctx, shown); err == nil && mode == store.ModeOnOpen && !containsFolder(folders, shown) {
					folders = append(folders, shown)
					c.mu.Lock()
					c.shownSynced[id] = c.cfg.Now()
					c.mu.Unlock()
				}
			}
			var covered map[model.FolderID]bool
			if sw, ok := s.(setWatcher); ok {
				covered = sw.Notifying()
			}
			for _, fid := range folders {
				if ctx.Err() != nil {
					return
				}
				if covered[fid] {
					continue
				}
				f, err := c.cfg.Store.Folder(ctx, fid)
				if err != nil {
					continue
				}
				t := c.begin(ctx, id)
				c.end(ctx, t, c.syncFolder(ctx, id, s, f))
			}
		}
	}
}

func containsFolder(list []model.FolderID, f model.FolderID) bool {
	for _, x := range list {
		if x == f {
			return true
		}
	}
	return false
}

// ShownFolder is the account's folder on screen, as the owner last listed it (Show).
func (c *Coordinator) ShownFolder(id model.AccountID) (model.FolderID, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	f, ok := c.shown[id]
	return f, ok
}

// FolderSyncs is how each of the account's folders is synced (its mode) and whether the owner is
// told of its new mail, in one read.
func (c *Coordinator) FolderSyncs(ctx context.Context, account model.AccountID) (map[model.FolderID]store.FolderSync, error) {
	out, err := c.cfg.Store.FolderSyncs(ctx, account)
	return out, storeErr(err)
}

// SyncMode is how a folder is synced, and the modes it may be (store.SyncMode's).
type SyncMode = store.SyncMode

// FolderSync is a folder's sync mode and alerts (store.FolderSync).
type FolderSync = store.FolderSync

const (
	ModeKept   = store.ModeKept
	ModeOnOpen = store.ModeOnOpen
	ModeNone   = store.ModeNone
)

// ErrNoSuchMode is a sync mode that is none of ModeKept, ModeOnOpen and ModeNone.
var ErrNoSuchMode = store.ErrNoSuchMode

// SetFolderSync sets how the folder is synced (mode, unless "") and whether the owner is told of
// its new mail (alerts, unless nil); the folder after. A folder now kept up to date is synced
// soon, with the rest.
func (c *Coordinator) SetFolderSync(ctx context.Context, folder model.FolderID, mode store.SyncMode, alerts *bool) (model.Folder, error) {
	ctx = ownersOwn(ctx)
	f, err := c.Folder(ctx, folder)
	if err != nil {
		return model.Folder{}, err
	}
	if f.Kind == model.FolderInbox && (mode != "" && mode != store.ModeKept || alerts != nil && !*alerts) {
		return model.Folder{}, ErrInboxAlwaysKept
	}
	if err := c.cfg.Store.SetFolderSync(ctx, folder, mode, alerts, c.cfg.Now()); errors.Is(err, store.ErrTooManyAlerts) {
		return model.Folder{}, ErrTooManyAlerts
	} else if err != nil {
		return model.Folder{}, storeErr(err)
	}
	f, err = c.Folder(ctx, folder)
	if err == nil && mode == store.ModeKept {
		c.pokePoll()
	}
	return f, err
}

// AlertFolders are the account's folders besides the Inbox whose new mail the owner is told of.
func (c *Coordinator) AlertFolders(ctx context.Context, account model.AccountID) ([]model.FolderID, error) {
	ids, err := c.cfg.Store.AlertFolders(ownersOwn(ctx), account)
	return ids, storeErr(err)
}

// MaxAlertFolders is the most folders besides the Inbox whose new mail the owner is told of.
const MaxAlertFolders = store.MaxAlertFolders

// ErrTooManyAlerts is one alerting folder past MaxAlertFolders.
var ErrTooManyAlerts = errors.New("mail: too many folders alert")

// ErrInboxAlwaysKept is a folder sync the Inbox cannot have: it is always kept up to date, and its
// new mail always told (its alerts are the account's).
var ErrInboxAlwaysKept = errors.New("mail: the Inbox is always kept up to date and its new mail told")
