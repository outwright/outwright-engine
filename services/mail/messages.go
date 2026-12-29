// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/outwright/outwright-engine/adapters/imap"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/store"
)

// madeWhenMissing are the kinds an account gets a folder of here when its server has none, and
// the name it is made with.
var madeWhenMissing = []struct {
	kind model.FolderKind
	name string
}{
	{model.FolderSent, "Sent"}, {model.FolderDrafts, "Drafts"}, {model.FolderTrash, "Trash"},
	{model.FolderJunk, "Junk"}, {model.FolderArchive, "Archive"},
}

// fillEmailIDs asks the server for the ids across folders of the selected folder's messages kept
// without one, the folder numbered uidValidity; nothing is asked of a server that gives none.
func (s *Syncer) fillEmailIDs(ctx context.Context, folder model.FolderID, uidValidity uint32, c *imap.Client) error {
	caps := c.Capabilities()
	if !caps["X-GM-EXT-1"] && !caps["OBJECTID"] {
		return nil
	}
	uids, err := s.store.UIDsWithoutEmailID(ctx, folder)
	if err != nil || len(uids) == 0 {
		return storeErr(err)
	}
	ids, err := c.EmailIDs(ctx, uids)
	if err != nil {
		return imapErr(err)
	}
	return storeErr(s.store.SetEmailIDs(ctx, folder, uidValidity, ids))
}

// folderKind is the kind of a folder of role, and whether it is shown. On Gmail (X-GM-EXT-1),
// only the special-use flags count (a label named Archive is a label), All Mail is the archive
// (moving a mail there takes only its Inbox label away), and Starred and Important are left out
// (a star is the mail's \Flagged flag); elsewhere they are folders like any other.
func folderKind(role imap.FolderRole, byName, gmail bool) (model.FolderKind, bool) {
	if gmail {
		if byName {
			return model.FolderOther, true
		}
		switch role {
		case imap.RoleAll:
			return model.FolderArchive, true
		case imap.RoleFlagged, imap.RoleImportant:
			return "", false
		}
	}
	kind := model.FolderKind(role)
	if !kind.Valid() {
		kind = model.FolderOther
	}
	return kind, true
}

// SyncFolder sends the queued changes, then brings the folder's sync window in step with the
// server. New mail comes in batches, each a turn of its own, so opening a message (a body fetch)
// waits for one batch at most and not for the whole folder. A ctx that ends fetches no further
// batch; the next sync brings in the rest. What the queue's run reports (RunActions: a send
// refused, the server asking to wait) is returned once the folder is in step; a refused mark, move,
// delete or folder change is the message's or the folder's, never the sync's failure.
func (s *Syncer) SyncFolder(ctx context.Context, folder model.FolderID) error {
	return s.bringIn(ctx, folder, true)
}

func (s *Syncer) bringIn(ctx context.Context, folder model.FolderID, sendingQueue bool) error {
	f, err := s.folder(ctx, folder)
	if err != nil {
		return err
	}
	var refusal error
	var next *newMail
	sendsLeft := false
	always := func() bool { return true }
	// The folder is selected once for the session: its batches go on the connection kept with it
	// selected (the broker hands it back), and select it again only on another. The session over,
	// the next user selects for itself.
	err = s.leased(ctx, syncRole(ctx), f.Path, awaitsTurn, always, func(ctx context.Context, l *Lease) error {
		c := l.Client()
		l.Selected("")
		refusal, sendsLeft = nil, false
		// Folders still numbered as JMAP numbered them (the account came back from it) take
		// IMAP's numbers before any uid is relied on.
		if err := s.leaveJMAP(ctx, c); err != nil {
			return err
		}
		// One left numbered by JMAP (too large to renumber) keeps what it holds: its sync waits.
		if numbered, err := s.numberedByJMAP(ctx, folder); err != nil {
			return err
		} else if numbered {
			return errNumberedByJMAP
		}
		if sendingQueue {
			r, left, err := s.runQueue(ctx, c)
			if err != nil {
				return err
			}
			refusal, sendsLeft = r, left
		}
		var err error
		next, err = s.syncMessages(ctx, folder, c, !sendingQueue)
		if err == nil && next != nil {
			l.Selected(f.Path)
		}
		return err
	})
	if err != nil {
		return err
	}
	if sendsLeft {
		// The sends the sync's run left: outside its turn and on no connection of its own, so the
		// owner's changes queued meanwhile are not held up by SMTP (RunActions).
		if err := s.RunActions(ctx); err != nil {
			var r *queueRefusal
			if !errors.As(err, &r) {
				return err
			}
			refusal = cmp.Or(refusal, err)
		}
	}
	for next != nil {
		if err := ctx.Err(); err != nil {
			return &SyncError{Kind: KindCancelled, Err: err}
		}
		mail := next
		if s.betweenBatches != nil {
			s.betweenBatches()
		}
		err := s.leased(ctx, syncRole(ctx), f.Path, awaitsTurn, always, func(ctx context.Context, l *Lease) error {
			selected := l.c.selected == f.Path
			l.Selected("")
			var err error
			next, err = s.fetchBatch(ctx, mail, l.Client(), selected)
			if err == nil && next != nil {
				l.Selected(f.Path)
			}
			return err
		})
		if err != nil {
			return err
		}
	}
	return refusal
}

// waitsForFolderChange is whether the folder's own create, or a rename of it or above it, is
// still queued: the server doesn't have it at its path yet.
func (s *Syncer) waitsForFolderChange(ctx context.Context, f model.Folder) (bool, error) {
	pending, err := s.store.Pending(ctx, s.Account().ID, maxPending)
	if err != nil {
		return false, storeErr(err)
	}
	queued := make([]model.Action, 0, len(pending))
	for _, p := range pending {
		queued = append(queued, p.Action)
	}
	return waits(f, queued), nil
}

// refreshFolders reads LIST into the store. A list without an Inbox is broken (every server has
// one), and nothing is changed for it.
func (s *Syncer) refreshFolders(ctx context.Context, c *imap.Client) error {
	listed, err := c.ListFolders(ctx)
	if err != nil {
		return imapErr(err)
	}
	if !slices.ContainsFunc(listed, func(f imap.Folder) bool { return f.Role == imap.RoleInbox }) {
		return &SyncError{Kind: KindIMAP, Err: imap.ErrProtocolViolation}
	}
	// A move back from JMAP not finished: the folders take IMAP's paths first, so none is taken
	// for gone by its JMAP path.
	if err := s.adoptLeft(ctx, func() ([]imap.Folder, error) { return listed, nil }, c.IsGmail()); err != nil {
		return err
	}
	a := s.Account()
	known, err := s.store.Folders(ctx, a.ID)
	if err != nil {
		return storeErr(err)
	}
	byPath := map[string]model.Folder{}
	for _, f := range known {
		if _, ok := byPath[f.Path]; !ok {
			byPath[f.Path] = f
		}
	}
	gmail := c.IsGmail()
	s.mu.Lock()
	s.gmail, s.foldersRead = gmail, true
	s.mu.Unlock()
	// A kind the account lacks gets a folder here, made on the server when first used, where the
	// server keeps its others; a reserved folder is one at that top.
	ns, err := c.PersonalNamespace(ctx)
	if err != nil {
		return imapErr(err)
	}
	prefix := madePrefix(listed)
	if ns != nil {
		prefix = ns.Prefix
	}
	listedPaths := map[string]bool{}
	var folders []model.Folder
	var views []string
	for _, f := range listed {
		listedPaths[f.Path] = true
		if f.Role == imap.RoleAll {
			views = append(views, f.Path)
		}
		if !f.Selectable || len(folders) >= maxFolders || reservedIMAPPath(s.reserved, f.Path, prefix, f.Delimiter) {
			continue
		}
		kind, shown := folderKind(f.Role, f.RoleByName, gmail)
		if !shown {
			continue
		}
		held := byPath[f.Path]
		folders = append(folders, model.Folder{
			Account: a.ID, Path: f.Path, Name: f.Name, Kind: kind, UIDValidity: held.UIDValidity,
			IsFavorite: held.IsFavorite, Delimiter: f.Delimiter,
		})
	}
	// Kept for the owner's folder edits, offline too.
	if b, err := json.Marshal(prefix); err == nil {
		if err := s.store.SetAccountSetting(ctx, a.ID, store.SettingFolderPrefix, string(b)); err != nil {
			return storeErr(err)
		}
	}
	for _, m := range madeWhenMissing {
		var serversOwn *model.Folder
		for i := range folders {
			if folders[i].Kind == m.kind {
				serversOwn = &folders[i]
				break
			}
		}
		path := prefix + m.name
		if serversOwn != nil {
			path = serversOwn.Path
		}
		// One made here before, at another place and still not on the server, gives way with what
		// waits on it: to the server's own folder of that kind, or to the right place. Only a path
		// this app makes counts: a server's own folder left out of one LIST stays.
		made := map[string]bool{m.name: true, "INBOX." + m.name: true, "INBOX/" + m.name: true}
		for _, earlier := range known {
			if earlier.Kind == m.kind && earlier.UIDValidity == 0 && earlier.Path != path && made[earlier.Path] &&
				!listedPaths[earlier.Path] {
				if err := s.store.AdoptFolder(ctx, earlier.ID, path); err != nil {
					return storeErr(err)
				}
				break
			}
		}
		if serversOwn == nil {
			folders = append(folders, model.Folder{
				Account: a.ID, Path: path, Name: m.name, Kind: m.kind, IsFavorite: byPath[path].IsFavorite,
			})
		}
	}
	// A folder change the server hasn't had yet stays as made here.
	pending, err := s.store.Pending(ctx, a.ID, maxPending)
	if err != nil {
		return storeErr(err)
	}
	queued := make([]model.Action, 0, len(pending))
	for _, p := range pending {
		queued = append(queued, p.Action)
	}
	folders = project(folders, known, queued)
	if err := s.store.ReplaceFolders(ctx, a.ID, folders); err != nil {
		return storeErr(err)
	}
	if err := s.store.MarkViews(ctx, a.ID, views); err != nil {
		return storeErr(err)
	}
	s.tellFolders(ctx, known)
	return nil
}

// tellFolders tells what the account's folders gained, changed and lost since before.
func (s *Syncer) tellFolders(ctx context.Context, before []model.Folder) {
	tellFolderChanges(ctx, s.store, s.Account().ID, before, s.folders)
}

// tellFolderChanges tells tell what the account's folders gained, changed and lost since before.
func tellFolderChanges(ctx context.Context, st *store.Store, account model.AccountID, before []model.Folder,
	tell func(added, changed, removed []model.FolderID)) {
	if tell == nil {
		return
	}
	after, err := st.Folders(ctx, account)
	if err != nil {
		return
	}
	was := map[model.FolderID]model.Folder{}
	for _, f := range before {
		was[f.ID] = f
	}
	var added, changed, removed []model.FolderID
	for _, f := range after {
		old, ok := was[f.ID]
		switch {
		case !ok:
			added = append(added, f.ID)
		case old.Path != f.Path || old.Name != f.Name || old.Kind != f.Kind:
			changed = append(changed, f.ID)
		}
		delete(was, f.ID)
	}
	for id := range was {
		removed = append(removed, id)
	}
	slices.Sort(removed)
	if len(added)+len(changed)+len(removed) > 0 {
		tell(added, changed, removed)
	}
}

// madePrefix is `INBOX` and the server's delimiter when every folder but the Inbox is under it,
// as on servers that refuse folders anywhere else; else "".
func madePrefix(listed []imap.Folder) string {
	i := slices.IndexFunc(listed, func(f imap.Folder) bool { return f.Role == imap.RoleInbox })
	if i < 0 || listed[i].Delimiter == "" {
		return ""
	}
	prefix := "INBOX" + listed[i].Delimiter
	others := 0
	for _, f := range listed {
		if f.Role == imap.RoleInbox {
			continue
		}
		others++
		if !strings.HasPrefix(strings.ToUpper(f.Path), strings.ToUpper(prefix)) {
			return ""
		}
	}
	if others == 0 {
		return ""
	}
	return prefix
}

// newMail is a folder's new mail still to be fetched: each batch is a turn of its own.
type newMail struct {
	folder      model.Folder
	uidValidity uint32
	uids        []uint32
	builder     *rowBuilder
	// status and windowStart are the sync's, kept once every uid is fetched and kept (heldWhole);
	// short is that one was not (marked \Deleted, or gone meanwhile).
	status      imap.FolderStatus
	windowStart time.Time
	short       bool
}

// syncMessages selects the folder, brings the flags held in step (by mod-sequence where the
// server keeps them) and fetches the first batch of new mail; it returns what is left of it.
func (s *Syncer) syncMessages(ctx context.Context, id model.FolderID, c *imap.Client, keepQueued bool) (*newMail, error) {
	folder, err := s.folder(ctx, id)
	if err != nil {
		return nil, err
	}
	// The server doesn't have the folder at its path yet: nothing to sync until its change runs.
	if waiting, err := s.waitsForFolderChange(ctx, folder); err != nil || waiting {
		return nil, err
	}
	known, err := heldSpan(ctx, s.store, id)
	if err != nil {
		return nil, err
	}
	remembered := folder.HighestModSeq
	point := resyncPoint(folder, remembered, known)
	status, changes, err := c.SelectFrom(ctx, folder.Path, point)
	if err != nil {
		// A folder made here the server has not been asked to make yet: nothing to fetch.
		if (errors.Is(err, imap.ErrFolderMissing) || errors.Is(err, imap.ErrNo)) && folder.UIDValidity == 0 {
			return nil, nil
		}
		if point != nil {
			// An answer to the point that failed would fail again: the next sync goes in full.
			_ = s.store.SetFolderState(ctx, id, folder.UIDValidity, 0)
		}
		return nil, imapErr(err)
	}
	s.sawFolder(id, status)
	renumbered := folder.UIDValidity != 0 && status.UIDValidity != folder.UIDValidity
	if !renumbered && folder.UIDValidity != 0 {
		// Mail kept without the server's ids (kept before they were read, or a draft or sent mail
		// written here) gets them, so a mail in two folders is shown once.
		if err := s.fillEmailIDs(ctx, id, status.UIDValidity, c); err != nil {
			return nil, err
		}
	}
	switch {
	case folder.UIDValidity == 0:
		// First look at a folder known only here (the Archive made for a move): what was moved
		// into it was numbered by this server, so it stays, under the server's UIDVALIDITY.
		if err := s.store.SetFolderState(ctx, id, status.UIDValidity, 0); err != nil {
			return nil, storeErr(err)
		}
	case renumbered:
		// The numbers held mean nothing now: everything held from the folder goes and is fetched
		// again, never mixed with the new numbers.
		if err := s.dropFolder(ctx, id, status.UIDValidity); err != nil {
			return nil, err
		}
		if known, err = heldSpan(ctx, s.store, id); err != nil {
			return nil, err
		}
		remembered = 0
	}
	windowStart := s.now().Add(-syncWindow(ctx, s.store, folder.Account))
	unchanged := !renumbered && s.unchangedSince(ctx, id, status, windowStart)
	since := resync{remembered: remembered, asked: changes != nil, status: status, unchanged: unchanged}
	if changes != nil {
		since.changes = *changes
	}
	deleted, err := s.reconcile(ctx, id, known, c, since, keepQueued)
	if err != nil {
		return nil, err
	}
	if unchanged && len(deleted) == 0 {
		// Nothing come since the folder was held whole: no new mail to look for.
		return nil, nil
	}
	from, grown := s.grownSince(ctx, id, status, windowStart, len(deleted))
	s.forgetWhole(id)
	inWindow, err := c.UIDsSince(ctx, windowStart)
	if err != nil {
		return nil, imapErr(err)
	}
	if grown {
		// Held whole before, and only new mail come since: only uids from the UIDNEXT then on can be
		// new (RFC 3501 › 2.3.1.1), so the rest of the window is not looked up again.
		inWindow = slices.DeleteFunc(inWindow, func(uid uint32) bool { return uid < from })
	}
	skip, err := s.notNew(ctx, id, inWindow)
	if err != nil {
		return nil, err
	}
	// Removed just now for the server's \Deleted mark, which the server still lists: not new.
	maps.Copy(skip, deleted)
	fresh := freshUIDs(inWindow, skip)
	if len(fresh) == 0 {
		// Held whole, unless a message the server marked \Deleted was let go of: unmarked again
		// (nothing added or removed), only a look for new mail brings it back.
		if len(deleted) == 0 {
			s.heldWhole(ctx, id, status, windowStart)
		}
		return nil, nil
	}
	b, err := s.newRowBuilder(ctx, folder)
	if err != nil {
		return nil, err
	}
	// Newest first: the first batch is the mail the owner reads first (a large folder takes several,
	// and a phone may get only a moment to sync).
	slices.Sort(fresh)
	slices.Reverse(fresh)
	return s.fetchBatch(ctx, &newMail{folder: folder, uidValidity: status.UIDValidity, uids: fresh, builder: b,
		status: status, windowStart: windowStart}, c, true)
}

// folder is one of the account's folders.
func (s *Syncer) folder(ctx context.Context, id model.FolderID) (model.Folder, error) {
	f, err := s.store.Folder(ctx, id)
	if err != nil {
		return model.Folder{}, storeErr(err)
	}
	if f.Account != s.Account().ID {
		return model.Folder{}, ErrNoSuchFolder
	}
	return f, nil
}

// notNew is those of the server's candidates not to fetch as new: those held here (looked up by
// their uids), and those the owner moved away whose move the server has still to hear of.
func (s *Syncer) notNew(ctx context.Context, folder model.FolderID, candidates []uint32) (map[uint32]bool, error) {
	held, err := s.store.HeldUIDs(ctx, folder, candidates)
	if err != nil {
		return nil, storeErr(err)
	}
	away, err := s.store.MovedAwayUIDs(ctx, folder)
	if err != nil {
		return nil, storeErr(err)
	}
	out := make(map[uint32]bool, len(held)+len(away))
	for uid := range held {
		out[uid] = true
	}
	maps.Copy(out, away)
	return out, nil
}

// freshUIDs is uids without those in skip, each once.
func freshUIDs(uids []uint32, skip map[uint32]bool) []uint32 {
	seen := map[uint32]bool{}
	var out []uint32
	for _, uid := range uids {
		if !skip[uid] && !seen[uid] {
			seen[uid] = true
			out = append(out, uid)
		}
	}
	return out
}

// fetchBatch fetches one batch of new mail and returns what is left. Unless the connection kept
// the folder selected since the last batch (selected), the folder is selected again, and a
// renumbered folder ends the fetch (the next synchronisation starts it over); a folder selected
// all along cannot have been renumbered (RFC 3501 › 2.3.1.1).
func (s *Syncer) fetchBatch(ctx context.Context, mail *newMail, c *imap.Client, selected bool) (*newMail, error) {
	if !selected {
		status, err := c.Select(ctx, mail.folder.Path)
		if err != nil {
			return nil, imapErr(err)
		}
		if status.UIDValidity != mail.uidValidity {
			return nil, nil
		}
	}
	// The batch goes in pieces: between them, the turn is handed over to the owner's changes
	// waiting for it (the rest of the batch is the next one's).
	done := 0
	size := s.batchRows()
	for done < min(size, len(mail.uids)) {
		if done > 0 && s.lock.OwnerWaiting() {
			break
		}
		piece := mail.uids[done:min(done+s.batchPieceRows(), size, len(mail.uids))]
		kept, err := s.storeSummaries(ctx, mail.folder, mail.builder, piece, c, true)
		if err != nil {
			return nil, err
		}
		mail.short = mail.short || len(kept) < len(piece)
		done += len(piece)
	}
	rest := mail.uids[done:]
	if len(rest) == 0 {
		if !mail.short {
			s.heldWhole(ctx, mail.folder.ID, mail.status, mail.windowStart)
		}
		return nil, nil
	}
	next := *mail
	next.uids = rest
	return &next, nil
}

// storeSummaries fetches the summaries of uids and keeps them, those marked \Deleted left out, and
// tells them added (synced: by a sync of the folder); the ids kept.
func (s *Syncer) storeSummaries(ctx context.Context, folder model.Folder, b *rowBuilder, uids []uint32, c *imap.Client, synced bool) ([]model.MessageID, error) {
	summaries, err := c.Summaries(ctx, uids)
	if err != nil {
		return nil, imapErr(err)
	}
	rows := make([]model.MessageRow, 0, len(summaries))
	sums := make([]summary, 0, len(summaries))
	for _, sum := range summaries {
		if !slices.Contains(sum.Flags, `\Deleted`) {
			one := summaryOf(sum)
			rows = append(rows, b.row(ctx, one))
			sums = append(sums, one)
		}
	}
	if len(rows) == 0 {
		return nil, nil
	}
	if synced {
		// Only a sync's rows wait for fetching ahead: a search on the server matches what it
		// brought in by what is stored at once (keepMatching), and older mail is outside the window.
		marked := make([]*model.MessageRow, len(rows))
		for i := range rows {
			marked[i] = &rows[i]
		}
		markAwaiting(ctx, s.store, folder, s.now(), marked)
	}
	ids, err := s.store.UpsertMessages(ctx, folder.ID, rows)
	if err != nil {
		return nil, storeErr(err)
	}
	kept := s.keepWhatCame(ctx, folder, ids, sums)
	told := ids
	if synced && kept == nil {
		// A blocked sender's mail is moved before the rows are told: nothing announces it.
		received := make([]time.Time, 0, len(sums))
		for _, sum := range sums {
			received = append(received, sum.Date)
		}
		told = s.blocks.sortStored(ctx, folder, ids, rows, received)
	}
	s.tell(Change{Folder: folder.ID, Added: told, Synced: synced})
	return ids, kept
}

// keepWhatCame keeps what the summaries of the messages ids brought besides their rows: their
// keywords, each one's attachment list, and the body of one that came whole (a small message), kept closed as a
// body fetched ahead is (nothing decrypted for a message not opened).
func (s *Syncer) keepWhatCame(ctx context.Context, folder model.Folder, ids []model.MessageID, sums []summary) error {
	keywords := map[uint32][]string{}
	for i := range ids {
		if i < len(sums) && len(sums[i].Keywords) > 0 {
			keywords[sums[i].UID] = sums[i].Keywords
		}
	}
	if len(keywords) > 0 {
		if err := s.store.SetKeywords(ctx, folder.ID, keywords); err != nil {
			return storeErr(err)
		}
	}
	// The batch's attachment lists in one write, and its whole small messages in one group.
	lists := map[model.MessageID][]store.Attachment{}
	var small []int
	for i, id := range ids {
		if i >= len(sums) {
			break
		}
		if list := attachmentsOf(sums[i].Structure); len(list) > 0 {
			lists[id] = list
		}
		// Junk (hostile) and Trash are never held ahead: their mail waits for its open, unindexed.
		if sums[i].Whole != nil && folder.Kind != model.FolderJunk && folder.Kind != model.FolderTrash {
			small = append(small, i)
		}
	}
	// The whole small messages' rows in one read.
	asked := make([]model.MessageID, 0, len(small))
	for _, i := range small {
		asked = append(asked, ids[i])
	}
	listed, err := s.store.MessagesByID(ctx, asked)
	if err != nil {
		return storeErr(err)
	}
	rowOf := make(map[model.MessageID]model.MessageRow, len(listed))
	for _, l := range listed {
		rowOf[l.Row.ID] = l.Row
	}
	var whole []aheadBody
	for _, i := range small {
		row, ok := rowOf[ids[i]]
		if !ok {
			return storeErr(store.ErrNoSuchMessage)
		}
		if !row.HasBody {
			whole = append(whole, aheadBody{row: row, raw: sums[i].Whole})
		}
	}
	if err := s.store.SetAttachmentLists(ctx, lists); err != nil {
		return storeErr(err)
	}
	if len(whole) == 0 {
		return nil
	}
	ks, err := keepAheadGroup(ctx, s.store, s.protections, s.Account(), folder.Kind, whole, aheadTell(s.tell))
	if err != nil {
		return err
	}
	for _, k := range ks {
		s.keptAtSync(k.ids)
	}
	return nil
}
