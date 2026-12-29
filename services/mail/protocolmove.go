// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"context"
	"errors"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/outwright/outwright-engine/adapters/imap"
	"github.com/outwright/outwright-engine/adapters/jmap"
	"github.com/outwright/outwright-engine/adapters/mime"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/accounts"
	"github.com/outwright/outwright-engine/services/activity"
	"github.com/outwright/outwright-engine/store"
)

// Which protocol an account's mail comes over, and its move from one to the other. A server whose
// provider may offer JMAP is asked at each start and when the account is added; an account moves
// to JMAP only once a session was read and an Email/get answered, and the owner's Use JMAP is on.
// It moves back only when Use JMAP is turned off, or when JMAP refused (a 404, no mail in the
// session) on refusalsToMoveBack syncs in a row spread in time; a network failure, a timeout or a busy server
// never moves it, so an account never flips back and forth. The owner is asked nothing and loses
// nothing: the changes queued go over the old protocol while it answers (else over the new one,
// matched), the folders keep their ids and favourites, and the messages their ids, bodies, opened
// marks and invitation state wherever they are matched (JMAPSyncer's match).

// refusalsToMoveBack is how many syncs in a row JMAP must refuse, each at least refusalSpacing
// after the last one counted, before an account goes back to IMAP: refusals a few seconds apart
// (a watch retried at 2, 4, 8 s) are one. Three spread so are JMAP refused for at least 10
// minutes: a server restarting behind its proxy (which answers 404 meanwhile) is back within a
// minute or two, a server that no longer offers JMAP refuses for good.
const refusalsToMoveBack = 3

// refusalSpacing is how far apart in time refusals must be to count as more than one.
const refusalSpacing = 5 * time.Minute

// refusalCount is the refusals counted in a row for an account, and when the last one counted was.
type refusalCount struct {
	n    int
	last time.Time
}

// DecideProtocols decides every account's protocol as at a start: each account whose provider
// may offer JMAP and whose mail comes over IMAP has its server asked (accounts.ProbeJMAP), and moves
// to JMAP when it offers it and Use JMAP is on; one over JMAP with Use JMAP off moves back. One
// account at a time; the failures of the moves, the other accounts still decided.
func (c *Coordinator) DecideProtocols(ctx context.Context) error {
	list, err := c.cfg.Store.Accounts(ctx)
	if err != nil {
		return storeErr(err)
	}
	var errs []error
	for _, a := range list {
		if err := c.decideProtocol(ctx, a, decideAtStart); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// decideProtocols decides in the background, for an engine that runs: the accounts asked about
// (for nil, at a start, every one not asked yet in this process: a phone's every return to the
// foreground is no start) have their servers asked, every other moves only where its setting calls
// for it.
func (c *Coordinator) decideProtocols(asked map[model.AccountID]bool) {
	c.mu.Lock()
	run := c.run
	c.mu.Unlock()
	if run == nil || run.Err() != nil || c.cfg.Accounts == nil {
		return
	}
	c.goOwn(func() {
		if hook := c.afterDecide; hook != nil {
			defer hook()
		}
		list, err := c.cfg.Store.Accounts(run)
		if err != nil {
			return
		}
		for _, a := range list {
			c.mu.Lock()
			when := decideOnChange
			switch {
			case asked[a.ID]:
				when = decideAtAdd
			case asked == nil && !c.probed[a.ID]:
				when = decideAtStart
			}
			c.mu.Unlock()
			if err := c.decideProtocol(run, a, when); err != nil {
				c.log.Warn("protocol move", "account", string(a.ID), "code", asSync(err).Code())
			}
		}
	})
}

// decideWhen is why an account's protocol is decided: it says whether its server is asked.
type decideWhen int

const (
	// decideOnChange: a setting changed; an account over IMAP is asked only when Use JMAP is on and
	// its server offered JMAP when last asked (the owner turned Use JMAP on), since it moves only on
	// an answer read now.
	decideOnChange decideWhen = iota
	// decideAtStart: the engine started, and its server is asked whatever Use JMAP says, so the
	// setting is shown wherever JMAP is offered.
	decideAtStart
	// decideAtAdd: the account was just added; its server is asked at the add only when Use JMAP
	// is on. One added with it off is asked by the poll the add sets off (decideProtocols(nil): an
	// account not asked yet in this process), seconds later, so its server's offer is known and the
	// setting shows; nothing moves while Use JMAP is off.
	decideAtAdd
)

// decideProtocol moves the account where its server's offer and Use JMAP call for, asking its
// server as when says.
func (c *Coordinator) decideProtocol(ctx context.Context, a model.Account, when decideWhen) error {
	probe := when != decideOnChange
	svc := c.cfg.Accounts
	if svc == nil || !svc.MayTryJMAP(a) || !c.carried(a) {
		return nil
	}
	use, err := svc.UseJMAP(ctx, a.ID)
	if err != nil {
		return storeErr(err)
	}
	switch a.MailVia {
	case model.MailViaJMAP:
		if !use {
			return c.moveProtocol(ctx, a, model.MailViaIMAP)
		}
	case model.MailViaIMAP:
		if when == decideAtAdd && !use {
			return nil
		}
		if !probe {
			offered, err := svc.JMAPOffered(ctx, a.ID)
			if err != nil {
				return storeErr(err)
			}
			if !use || !offered {
				return nil
			}
		}
		c.mu.Lock()
		c.probed[a.ID] = true
		c.mu.Unlock()
		offered, err := svc.ProbeJMAP(ctx, a)
		if err != nil {
			// Out of reach, timed out: nothing is known, and nothing moves; the server is asked
			// again at the next poll (poll). A sign-in it refused is asked again only at the next
			// start of the engine: a refused password sent at every poll (96 a day) is what a
			// server's fail2ban bans an address for, IMAP with it.
			if !errors.Is(err, jmap.ErrAuth) {
				c.mu.Lock()
				delete(c.probed, a.ID)
				c.mu.Unlock()
			}
			c.log.Info("jmap probe", "account", string(a.ID), "code", asSync(jmapErr(err)).Code())
			return nil
		}
		if offered && use {
			return c.moveProtocol(ctx, a, model.MailViaJMAP)
		}
	}
	return nil
}

// JMAPOffered is whether the account's server offered JMAP when last asked; false when it did not
// or nothing can say.
func (c *Coordinator) JMAPOffered(ctx context.Context, id model.AccountID) bool {
	if c.cfg.Accounts == nil {
		return false
	}
	offered, err := c.cfg.Accounts.JMAPOffered(ctx, id)
	return err == nil && offered
}

// ServerSignIn is whether the account may sign in on its own server's page
// (accounts.Service.ServerSignIn); false when that cannot be read.
func (c *Coordinator) ServerSignIn(ctx context.Context, a model.Account) bool {
	if c.cfg.Accounts == nil {
		return false
	}
	on, err := c.cfg.Accounts.ServerSignIn(ctx, a)
	return err == nil && on
}

// carried is whether the account is one the coordinator syncs (its provider in the build).
func (c *Coordinator) carried(a model.Account) bool {
	return c.cfg.Accounts == nil || c.cfg.Accounts.Providers == nil || c.cfg.Accounts.Providers.Carries(a)
}

// noteRefusal counts the syncs of an account over JMAP that JMAP refused in a row, spread in time
// (refusalSpacing): a sync that succeeds starts the count again, a failure that is no refusal
// leaves it as it is. At refusalsToMoveBack the server is taken as no longer offering JMAP, and the
// account goes back to IMAP: on the coordinator's run (or until Stop), off the turn that counted.
func (c *Coordinator) noteRefusal(_ context.Context, id model.AccountID, err error) {
	now := c.cfg.Now()
	c.mu.Lock()
	e, ok := c.entries[id]
	if !ok || e.account.MailVia != model.MailViaJMAP {
		c.mu.Unlock()
		return
	}
	switch {
	case err == nil:
		delete(c.refusals, id)
	case accounts.JMAPRefused(err):
		r := c.refusals[id]
		if r.n == 0 || now.Sub(r.last) >= refusalSpacing {
			r.n, r.last = r.n+1, now
		}
		c.refusals[id] = r
	}
	n, a := c.refusals[id].n, e.account
	if n >= refusalsToMoveBack {
		delete(c.refusals, id)
	}
	run := c.run
	if run == nil || run.Err() != nil {
		run = c.stopped
	}
	c.mu.Unlock()
	if n < refusalsToMoveBack {
		return
	}
	c.moves.Add(1)
	begun := c.goOwn(func() {
		defer c.moves.Done()
		if c.cfg.Accounts != nil {
			if err := c.cfg.Accounts.SetJMAPOffered(run, id, false); err != nil && !errors.Is(err, store.ErrNoSuchAccount) {
				c.log.Warn("protocol move", "account", string(id), "code", asSync(storeErr(err)).Code())
			}
		}
		if err := c.moveProtocol(run, a, model.MailViaIMAP); err != nil {
			c.log.Warn("protocol move", "account", string(id), "code", asSync(err).Code())
		}
	})
	if !begun {
		c.moves.Done()
	}
}

// moveProtocol moves the account's mail to the protocol to, one account at a time, as sync work on
// the board: the changes queued go over the old protocol first while it answers; the account is
// kept on the new one and given its syncer; then its folders are matched (by role, else path:
// their ids and favourites kept) and each folder that holds mail is brought in, the Inbox first,
// its messages matched newest first (their ids, bodies and marks kept), what is still queued sent
// first, translated through the match. Lists and opens are served from what is held meanwhile.
func (c *Coordinator) moveProtocol(ctx context.Context, a model.Account, to model.MailVia) error {
	c.moving.Lock()
	defer c.moving.Unlock()
	// What was read before the move waited its turn (or asked the server) may be old: the account
	// as it is now, and Use JMAP as the owner has it now, decide.
	a, err := c.cfg.Store.Account(ctx, a.ID)
	if err != nil {
		return storeErr(err)
	}
	if a.MailVia == to {
		return nil
	}
	if to == model.MailViaJMAP && c.cfg.Accounts != nil {
		use, err := c.cfg.Accounts.UseJMAP(ctx, a.ID)
		if err != nil {
			return storeErr(err)
		}
		if !use {
			return nil
		}
	}
	piece := c.cfg.Board.StartIn(a.ID, activity.KindSync, activity.AreaProtocol)
	defer piece.End("move", 0, 0)
	if old, ok := c.Syncer(a.ID); ok && old.Account().MailVia == a.MailVia {
		if err := old.RunActions(ctx); err != nil {
			// The old protocol does not answer: what is queued goes over the new one.
			c.log.Info("protocol move", "account", string(a.ID), "queue", asSync(err).Code())
		}
	}
	err = c.cfg.Store.ChangeAccount(ctx, a.ID, func(current model.Account) (model.Account, error) {
		current.MailVia = to
		return current, nil
	})
	if err != nil {
		return storeErr(err)
	}
	if to == model.MailViaJMAP {
		// What JMAP numbered before, should the account have come over it once, is matched anew.
		if err := c.cfg.Store.ForgetJMAPMail(ctx, a.ID); err != nil {
			return storeErr(err)
		}
	}
	c.current(ctx)
	s, ok := c.Syncer(a.ID)
	if !ok {
		return nil
	}
	if is, ok := s.(*Syncer); ok {
		// Back over IMAP: the folders take the paths IMAP lists, their messages its uids. Cut short
		// here, the next sync takes it up again (adoptLeft).
		if err := is.inTurn(ctx, RoleSync, func(ctx context.Context, c *imap.Client) error { return is.leaveJMAP(ctx, c) }); err != nil {
			return err
		}
	}
	if err := s.SyncFolders(ctx); err != nil {
		return err
	}
	folders, err := c.cfg.Store.Folders(ctx, a.ID)
	if err != nil {
		return storeErr(err)
	}
	slices.SortStableFunc(folders, func(x, y model.Folder) int {
		return boolRank(x.Kind != model.FolderInbox) - boolRank(y.Kind != model.FolderInbox)
	})
	var errs []error
	for _, f := range folders {
		held, err := c.cfg.Store.HeldIn(ctx, []model.FolderID{f.ID})
		if err != nil {
			return storeErr(err)
		}
		if held == 0 && f.Kind != model.FolderInbox {
			continue
		}
		if err := s.SyncFolder(ctx, f.ID); err != nil {
			errs = append(errs, err)
		}
	}
	c.Changed(a.ID)
	return errors.Join(errs...)
}

// The pages of a folder's messages read for its renumbering: a folder of more than
// defaultRenumberPages pages of defaultRenumberPage is not renumbered, and keeps what it holds.
const (
	defaultRenumberPages = 100
	defaultRenumberPage  = store.MaxCandidates
)

// renumberPageRows is how many messages a page of a folder's renumbering holds.
func (s *Syncer) renumberPageRows() int {
	if s.renumberSize > 0 {
		return s.renumberSize
	}
	return defaultRenumberPage
}

// renumberPageCount is how many pages a folder may take to be renumbered.
func (s *Syncer) renumberPageCount() int {
	if s.renumberPages > 0 {
		return s.renumberPages
	}
	return defaultRenumberPages
}

// errFolderTooLarge is a folder too large to renumber whole: nothing of it is dropped.
var errFolderTooLarge = &SyncError{Kind: KindIMAP, Err: errors.New("mail: a folder too large to renumber")}

// errSelectRefused is a folder the server lists but would not select (a NO that is no
// NONEXISTENT) while it was to be renumbered: nothing of it is dropped, and it is tried again.
var errSelectRefused = &SyncError{Kind: KindIMAP, Err: errors.New("mail: a folder to renumber the server would not select")}

// allHeld is every message of the folder's match (HeldCandidates), page by page; a folder of more
// than maxRenumberPages pages is errFolderTooLarge, so nothing it holds is taken for gone.
func (s *Syncer) allHeld(ctx context.Context, id model.FolderID) ([]store.MoveCandidate, error) {
	size := s.renumberPageRows()
	page, err := s.store.HeldCandidates(ctx, id, size)
	if err != nil {
		return nil, storeErr(err)
	}
	all := page
	for range s.renumberPageCount() {
		if len(page) < size {
			return all, nil
		}
		if page, err = s.store.HeldCandidatesAfter(ctx, id, size, page[len(page)-1]); err != nil {
			return nil, storeErr(err)
		}
		all = append(all, page...)
	}
	return nil, errFolderTooLarge
}

func boolRank(b bool) int {
	if b {
		return 1
	}
	return 0
}

// sharedPath is a folder's path with its delimiter as "/" and the "INBOX" a server keeps every
// folder under left out, so the same folder over IMAP and over JMAP has the same one.
func sharedPath(path, delimiter string) string {
	if delimiter != "" && delimiter != jmapDelimiter {
		path = strings.ReplaceAll(path, delimiter, jmapDelimiter)
	}
	const under = "INBOX" + jmapDelimiter
	if len(path) > len(under) && strings.EqualFold(path[:len(under)], under) {
		path = path[len(under):]
	}
	return path
}

// adoptLeft is adopt of the listing while folders numbered by JMAP are still held: a move back to
// IMAP cut short anywhere is taken up again before anything matches the folders by IMAP's paths
// (refreshFolders) or relies on a uid (leaveJMAP). Nothing once the move is done.
func (s *Syncer) adoptLeft(ctx context.Context, listed func() ([]imap.Folder, error), gmail bool) error {
	left, err := s.store.JMAPFolders(ctx, s.Account().ID)
	if err != nil || len(left) == 0 {
		return storeErr(err)
	}
	folders, err := listed()
	if err != nil {
		return err
	}
	return s.adopt(ctx, folders, gmail)
}

// adopt gives the folders held from another protocol the paths the server lists them under over
// IMAP (adoptions: a special folder by its kind, any other by its path, sharedPath), and tells it.
// Their ids and favourites stay; their messages, numbered by the other protocol, are renumbered
// (leaveJMAP).
func (s *Syncer) adopt(ctx context.Context, listed []imap.Folder, gmail bool) error {
	a := s.Account()
	known, err := s.store.Folders(ctx, a.ID)
	if err != nil {
		return storeErr(err)
	}
	moves, delimiter := adoptions(listed, known, gmail)
	if len(moves) == 0 {
		return nil
	}
	retired, err := s.store.RepathFolders(ctx, a.ID, moves, delimiter)
	if err != nil {
		return storeErr(err)
	}
	for _, r := range retired {
		s.tell(Change{Folder: r.Folder, Removed: r.Removed, Threads: r.Threads})
		s.tell(Change{Folder: r.To, Removed: r.Replaced, Threads: r.ReplacedThreads, Added: r.Moved})
	}
	return nil
}

// adoptions are the held folders to move to the listed paths, and the listing's delimiter.
func adoptions(listed []imap.Folder, known []model.Folder, gmail bool) (map[model.FolderID]string, string) {
	moves := map[model.FolderID]string{}
	delimiter := ""
	taken := map[model.FolderID]bool{}
	atPath := map[string]bool{}
	for _, k := range known {
		atPath[k.Path] = true
	}
	for _, f := range listed {
		if delimiter == "" {
			delimiter = f.Delimiter
		}
		if !f.Selectable || atPath[f.Path] {
			continue
		}
		kind, shown := folderKind(f.Role, f.RoleByName, gmail)
		if !shown {
			continue
		}
		for _, k := range known {
			if taken[k.ID] {
				continue
			}
			same := kind != model.FolderOther && k.Kind == kind ||
				kind == model.FolderOther && k.Kind == model.FolderOther && sharedPath(k.Path, k.Delimiter) == sharedPath(f.Path, f.Delimiter)
			if same && k.Path != f.Path {
				moves[k.ID], taken[k.ID] = f.Path, true
				break
			}
		}
	}
	return moves, delimiter
}

// leaveJMAP numbers, as IMAP numbers them, the messages of every folder still numbered as JMAP
// numbered them (the account came back from JMAP), before anything over IMAP relies on a uid: a
// folder's sync, the queue. Each folder is renumbered whole in one write (renumber); one the
// server no longer lists drops what it held; one too large to renumber is left as it is, and the
// rest go on. With the account's turn and c held.
func (s *Syncer) leaveJMAP(ctx context.Context, c *imap.Client) error {
	folders, err := s.store.JMAPFolders(ctx, s.Account().ID)
	if err != nil || len(folders) == 0 {
		return storeErr(err)
	}
	listed := func() ([]imap.Folder, error) {
		l, err := c.ListFolders(ctx)
		return l, imapErr(err)
	}
	if err := s.adoptLeft(ctx, listed, c.IsGmail()); err != nil {
		return err
	}
	for _, id := range folders {
		// A folder too large to renumber, or one the server would not select now, keeps what it
		// holds, numbered as JMAP numbered it, and holds up no other: nothing in it is asked of the
		// server by uid (numberedByJMAP) until it is renumbered.
		if err := s.renumber(ctx, c, id); err != nil && !errors.Is(err, errFolderTooLarge) && !errors.Is(err, errSelectRefused) {
			return err
		}
	}
	return nil
}

// errNumberedByJMAP is a folder whose messages are still numbered as JMAP numbered them (a move
// back to IMAP not done yet, or a folder too large to renumber): its sync, its messages' bodies and
// the changes queued in it wait, since its uids are not the server's.
var errNumberedByJMAP = &SyncError{Kind: KindIMAP, Err: errors.New("mail: a folder still numbered as JMAP numbered it")}

// numberedByJMAP is whether the folder's messages are still numbered as JMAP numbered them: it
// still has a Mailbox id (store.RenumberFolder takes it away).
func (s *Syncer) numberedByJMAP(ctx context.Context, folder model.FolderID) (bool, error) {
	_, _, ok, err := s.store.JMAPFolder(ctx, folder)
	return ok, storeErr(err)
}

// renumber matches the folder's messages held from JMAP to the server's over IMAP (matchHeld: by
// EMAILID, else by Message-ID with the size and date), newest first, every one held (page by page)
// against every message the server has since the oldest of them: each matched keeps its row (its
// id, body, opened mark, invitation state) under the server's uid, and the changes queued from the
// folder take theirs; what matched nothing goes.
func (s *Syncer) renumber(ctx context.Context, c *imap.Client, id model.FolderID) error {
	folder, err := s.folder(ctx, id)
	if err != nil {
		return err
	}
	status, err := c.Select(ctx, folder.Path)
	if errors.Is(err, imap.ErrNo) && !errors.Is(err, imap.ErrFolderMissing) {
		// Any other NO (the folder locked, a server's own reason) says nothing of the folder's
		// mail: unless the server no longer lists it, it stays numbered by JMAP until the next try.
		listed, lerr := c.ListFolders(ctx)
		if lerr != nil {
			return imapErr(lerr)
		}
		if slices.ContainsFunc(listed, func(f imap.Folder) bool { return f.Path == folder.Path && f.Selectable }) {
			return errSelectRefused
		}
		err = imap.ErrFolderMissing
	}
	if errors.Is(err, imap.ErrFolderMissing) {
		// Not on the server over IMAP: nothing held from it is numbered there.
		status, err = imap.FolderStatus{}, nil
	}
	if err != nil {
		return imapErr(err)
	}
	held, err := s.allHeld(ctx, id)
	if err != nil {
		return err
	}
	uids := map[model.MessageID]store.Renumbered{}
	if status.UIDValidity != 0 && len(held) > 0 {
		after := s.now().Add(-syncWindow(ctx, s.store, folder.Account))
		for _, h := range held {
			if !h.Date.IsZero() && h.Date.Before(after) {
				after = h.Date
			}
		}
		// A day before the oldest: the dates the two protocols give a message may be apart.
		listed, err := c.UIDsSince(ctx, after.Add(-moveDateSlack))
		if err != nil {
			return imapErr(err)
		}
		slices.Sort(listed)
		var found []serverMail
		for start := 0; start < len(listed); start += batch {
			sums, err := c.Summaries(ctx, listed[start:min(start+batch, len(listed))])
			if err != nil {
				return imapErr(err)
			}
			for _, sum := range sums {
				parsed, err := mime.ParseHeaders(sum.Headers, mime.DefaultLimits())
				if err != nil {
					parsed = mime.Message{}
				}
				found = append(found, serverMail{key: strconv.FormatUint(uint64(sum.UID), 10), emailID: sum.EmailID,
					messageID: parsed.MessageID, size: sum.Size, date: sum.InternalDate})
			}
		}
		emailIDs := map[string]string{}
		for _, f := range found {
			emailIDs[f.key] = f.emailID
		}
		for key, h := range matchHeld(held, found) {
			if uid, err := strconv.ParseUint(key, 10, 32); err == nil && uid > 0 {
				// The id across folders in IMAP's form, as the rows IMAP brings have it.
				uids[h.ID] = store.Renumbered{UID: uint32(uid), EmailID: emailIDs[key]}
			}
		}
	}
	var gone []model.MessageID
	err = eachHeldPage(ctx, s.store, id, 1, math.MaxUint32, s.indexPageRows(), func(page map[uint32]model.MessageID) error {
		for _, m := range page {
			if _, ok := uids[m]; !ok {
				gone = append(gone, m)
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	threads, err := s.store.ThreadsLeaving(ctx, gone)
	if err != nil {
		return storeErr(err)
	}
	if err := s.store.RenumberFolder(ctx, id, status.UIDValidity, uids); err != nil {
		return storeErr(err)
	}
	s.tell(Change{Folder: id, Removed: gone, Threads: threads})
	return nil
}
