// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	stdmime "mime"
	netmail "net/mail"
	"slices"
	"strings"
	"time"

	"github.com/outwright/outwright-engine/adapters/graph"
	"github.com/outwright/outwright-engine/adapters/imap"
	"github.com/outwright/outwright-engine/adapters/mime"
	"github.com/outwright/outwright-engine/adapters/retry"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/accounts"
	"github.com/outwright/outwright-engine/store"
)

const (
	// maxOutsideWindow is the most held messages dated before the window one sync of a folder
	// refreshes by id.
	maxOutsideWindow = 200
	// maxGraphBody is the largest message body read: IMAP's message limit.
	maxGraphBody = 64 << 20
	// maxDeltaPages bounds one sync of a folder; the next goes on from the link kept.
	maxDeltaPages = 10_000
	// maxOlderBatch is the most messages one look for older mail brings in.
	maxOlderBatch = 500
	// maxGraphFolderDepth is how deep a folder's parents are followed for its path.
	maxGraphFolderDepth = 64
	// graphDelimiter joins a Graph folder's path.
	graphDelimiter = "/"
	// mailScope is the consent Graph mail needs.
	mailScope = "Mail.ReadWrite"
)

// graphKinds are the kinds of Graph's well-known folders; any other folder is a plain one, and
// the Outbox is not shown.
var graphKinds = map[string]model.FolderKind{
	"inbox": model.FolderInbox, "sentitems": model.FolderSent, "drafts": model.FolderDrafts,
	"deleteditems": model.FolderTrash, "junkemail": model.FolderJunk, "archive": model.FolderArchive,
}

// graphClosed is the failure of a syncer retired under an operation.
func graphClosed() error { return &SyncError{Kind: KindGraph, Err: &graph.Error{Kind: graph.KindNet}} }

// exclusive runs body in the account's turn, unless the syncer is retired.
func (s *GraphSyncer) exclusive(ctx context.Context, body func(context.Context) error) error {
	ctx = model.WithMailbox(model.TurnOf(ctx), s.Account())
	if retry.IsPaced(ctx) {
		// The place on Graph is waited for before the account's turn, whose requests are unpaced
		// (as Syncer.pace).
		if c, err := s.client(ctx); err == nil {
			if err := c.Pace(ctx); err != nil {
				return &SyncError{Kind: KindCancelled, Err: err}
			}
		}
		ctx = retry.Unpaced(ctx)
	}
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
		return graphClosed()
	}
	return body(ctx)
}

// client is a Graph client on the account's Graph token.
func (s *GraphSyncer) client(ctx context.Context) (*graph.Client, error) {
	c, err := accounts.GraphClient(ctx, s.accounts, s.Account(), s.base, s.http)
	if err != nil {
		return nil, s.mailErr(ctx, err)
	}
	c.MaxPages = s.pageLimit
	return c, nil
}

// check asks Graph for the account's mailbox and Inbox, sending nothing (Coordinator.Check).
func (s *GraphSyncer) check(ctx context.Context) error {
	c, err := s.client(ctx)
	if err != nil {
		return err
	}
	return s.mailErr(ctx, c.CheckMail(ctx))
}

// scopeRecheck is how long a fresh token's answer that mail is granted stands: a 403 within it is
// mail blocked without renewing the token again (each renewal drops the token calendar sync uses).
const scopeRecheck = time.Hour

// mailErr is a Graph mail call's error as a SyncError. A 403 is consent missing ("sign in
// again") when a fresh Graph token of the account's (had through its one renewal) is not granted
// Mail.ReadWrite, else mail its organization blocks (ErrMailBlocked, never "sign in again"). A
// fresh token's answer that mail is granted stands for scopeRecheck.
func (s *GraphSyncer) mailErr(ctx context.Context, err error) error {
	if err == nil || !errors.Is(err, graph.ErrForbidden) {
		return graphErr(err)
	}
	now := s.now()
	s.mu.Lock()
	granted := !s.mailGrantedAt.IsZero() && now.Sub(s.mailGrantedAt) >= 0 && now.Sub(s.mailGrantedAt) < scopeRecheck
	s.mu.Unlock()
	if granted {
		return mailBlocked(err)
	}
	scopes, told, gerr := accounts.FreshGrantedScopes(ctx, s.accounts, s.Account(), accounts.ResourceGraph)
	switch {
	case !told:
		return &SyncError{Kind: KindNeedsSignIn, Err: err}
	case gerr != nil:
		return graphErr(gerr)
	case !accounts.HasScope(scopes, mailScope):
		return &SyncError{Kind: KindNeedsSignIn, Err: err}
	}
	s.mu.Lock()
	s.mailGrantedAt = now
	s.mu.Unlock()
	return mailBlocked(err)
}

// mailBlocked is ErrMailBlocked carrying Graph's refusal, so its log line names Graph's code.
func mailBlocked(err error) error {
	var ge *graph.Error
	if !errors.As(err, &ge) {
		return ErrMailBlocked
	}
	return &SyncError{Kind: KindGraph, Detail: DetailMailBlocked, Err: ge}
}

// tell passes a change on, when there is one and someone to tell.
func (s *GraphSyncer) tell(c Change) {
	if s.changes != nil && !c.empty() {
		s.changes(c)
	}
}

// folder is one of the account's folders.
func (s *GraphSyncer) folder(ctx context.Context, id model.FolderID) (model.Folder, error) {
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

// graphSlash is the delimiter written inside a path segment: "/" in modified UTF-7.
const graphSlash = "&AC8-"

// graphSegment is a Graph folder's name as a segment of its path: in modified UTF-7, as an IMAP
// server writes a folder's name and as a folder made here is named (wireName), and with each "/"
// in the name written as graphSlash, so the delimiter only ever joins segments: a folder named
// "Q1/Q2" is one folder, never Q2 under Q1.
func graphSegment(name string) string {
	parts := strings.Split(name, graphDelimiter)
	for i, p := range parts {
		parts[i] = imap.EncodeUTF7(p)
	}
	return strings.Join(parts, graphSlash)
}

// listedFolder is a Graph folder as the store keeps it: its path and kind.
type listedFolder struct {
	graph.MailFolder
	path string
	kind model.FolderKind
}

// listedFolders is the folders to show: each with its path (its parents' names joined), the
// Outbox, folders without a name or a path, and a reserved one at the top and those under it left
// out, each path once.
func listedFolders(listed []graph.MailFolder, reserved []string) []listedFolder {
	byID := map[string]graph.MailFolder{}
	for _, f := range listed {
		byID[f.ID] = f
	}
	paths := map[string]string{}
	var pathOf func(id string, depth int) (string, bool)
	pathOf = func(id string, depth int) (string, bool) {
		if p, ok := paths[id]; ok {
			return p, p != ""
		}
		f, ok := byID[id]
		if !ok || depth > maxGraphFolderDepth || f.DisplayName == "" {
			return "", false
		}
		paths[id] = "" // a cycle comes back here and finds no path
		_, held := byID[f.ParentID]
		top := !held || f.ParentID == ""
		if top && isReserved(reserved, f.DisplayName) {
			return "", false
		}
		path := graphSegment(f.DisplayName)
		if !top {
			parent, ok := pathOf(f.ParentID, depth+1)
			if !ok {
				return "", false
			}
			path = parent + graphDelimiter + path
		}
		paths[id] = path
		return path, true
	}
	seen := map[string]bool{}
	var out []listedFolder
	for _, f := range listed {
		if f.WellKnown == "outbox" || len(out) >= maxFolders {
			continue
		}
		path, ok := pathOf(f.ID, 0)
		if !ok || seen[path] {
			continue
		}
		seen[path] = true
		kind, special := graphKinds[f.WellKnown]
		if !special {
			kind = model.FolderOther
		}
		out = append(out, listedFolder{MailFolder: f, path: path, kind: kind})
	}
	return out
}

// SyncFolders reads Graph's mail folders into the store. A folder held keeps its row (its id,
// favourite mark and mail) when Graph has it under the same id, renamed or moved as Graph has
// it. On an account's first Graph sync (no folder held has a Graph id), a held special folder
// is matched by its kind and any other by its path; their mail is dropped and synced again over
// Graph, as are the changes queued on it, sends aside. A held folder Graph has not goes.
func (s *GraphSyncer) SyncFolders(ctx context.Context) error {
	return s.exclusive(ctx, func(ctx context.Context) error {
		c, err := s.client(ctx)
		if err != nil {
			return err
		}
		listed, err := c.MailFolders(ctx)
		if err != nil {
			return s.mailErr(ctx, err)
		}
		return s.refreshFolders(ctx, listedFolders(listed, s.reserved))
	})
}

// graphMatch is a listed folder and the held one it is, if any.
type graphMatch struct {
	listed listedFolder
	held   model.Folder
	found  bool
}

func (s *GraphSyncer) refreshFolders(ctx context.Context, listed []listedFolder) error {
	if !slices.ContainsFunc(listed, func(f listedFolder) bool { return f.kind == model.FolderInbox }) {
		return &SyncError{Kind: KindGraph, Err: &graph.Error{Kind: graph.KindMalformed}}
	}
	a := s.Account()
	known, err := s.store.Folders(ctx, a.ID)
	if err != nil {
		return storeErr(err)
	}
	byGraph := map[string]model.Folder{}
	graphOf := map[model.FolderID]string{}
	links := map[model.FolderID]string{}
	for _, k := range known {
		gid, link, ok, err := s.store.GraphFolder(ctx, k.ID)
		if err != nil {
			return storeErr(err)
		}
		if ok {
			byGraph[gid], graphOf[k.ID], links[k.ID] = k, gid, link
		}
	}
	first := len(byGraph) == 0
	if first && len(known) > 0 {
		if err := s.store.DropQueuedChanges(ctx, a.ID); err != nil {
			return storeErr(err)
		}
	}
	matches := s.match(listed, known, byGraph, first)
	// Renamed or moved on the server: the rows follow, under their new paths, all at once, so
	// folders that swap or shift names keep their own rows.
	moves := map[model.FolderID]string{}
	for _, m := range matches {
		if m.found && m.held.Path != m.listed.path {
			moves[m.held.ID] = m.listed.path
		}
	}
	retired, err := s.store.RepathFolders(ctx, a.ID, moves, graphDelimiter)
	if err != nil {
		return storeErr(err)
	}
	// A folder that gave way: the mail it dropped goes from the lists, what it handed on is in
	// the folder that took its path.
	for _, r := range retired {
		s.tell(Change{Folder: r.Folder, Removed: r.Removed, Threads: r.Threads})
		s.tell(Change{Folder: r.To, Removed: r.Replaced, Threads: r.ReplacedThreads, Added: r.Moved})
	}
	// A folder synced over IMAP before (held without a Graph id) starts over: its mail is synced
	// again over Graph. Its UIDVALIDITY says nothing: an IMAP server may have given it 1 too.
	for _, m := range matches {
		if _, onGraph := graphOf[m.held.ID]; m.found && !onGraph {
			if err := s.dropFolder(ctx, m.held.ID, graphUIDValidity); err != nil {
				return err
			}
		}
	}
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
			Account: a.ID, Path: m.listed.path, Name: m.listed.DisplayName, Kind: m.listed.kind,
			UIDValidity: graphUIDValidity, IsFavorite: favorite, Delimiter: graphDelimiter,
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
		if !ok || graphOf[id] == m.listed.ID {
			continue
		}
		if err := s.store.SetGraphFolder(ctx, id, m.listed.ID, ""); err != nil {
			return storeErr(err)
		}
	}
	if err := s.placeMadeFolders(ctx, a.ID, known, pending, first); err != nil {
		return err
	}
	tellFolderChanges(ctx, s.store, a.ID, known, s.folders)
	return nil
}

// placeMadeFolders keeps the account's folder edits on Graph's paths. Graph keeps every folder at
// the top or under another, with no prefix: the prefix an IMAP server had for made folders goes.
// On the account's first Graph sync, a folder made over IMAP whose create still waits takes its
// path in Graph's form (under its parent as Graph has it, at the top when it was made at the top
// of the IMAP server's folders), so its create lands on Graph rather than waiting on an IMAP path.
func (s *GraphSyncer) placeMadeFolders(ctx context.Context, account model.AccountID, known []model.Folder,
	pending []store.PendingAction, first bool) error {
	held, ok, err := s.store.AccountSetting(ctx, account, store.SettingFolderPrefix)
	if err != nil {
		return storeErr(err)
	}
	var prefix string
	if ok {
		_ = json.Unmarshal([]byte(held), &prefix)
	}
	if !ok || prefix != "" {
		if err := s.store.SetAccountSetting(ctx, account, store.SettingFolderPrefix, `""`); err != nil {
			return storeErr(err)
		}
	}
	if !first {
		return nil
	}
	now, err := s.store.Folders(ctx, account)
	if err != nil {
		return storeErr(err)
	}
	byID := map[model.FolderID]model.Folder{}
	for _, f := range now {
		byID[f.ID] = f
	}
	before := map[string]model.Folder{}
	for _, f := range known {
		before[f.Path] = f
	}
	placed := map[model.FolderID]string{}
	// In queue order: a parent made here is placed before the folder made under it.
	for _, p := range pending {
		f, ok := byID[p.Action.Folder]
		if p.Action.Kind != model.ActionCreateFolder || !ok {
			continue
		}
		path := graphSegment(graphName(f))
		if parent, under := imapParent(f, prefix); under {
			if held, ok := before[parent]; ok {
				if at, ok := placed[held.ID]; ok {
					path = at + graphDelimiter + path
				} else if at, ok := byID[held.ID]; ok {
					path = at.Path + graphDelimiter + path
				}
			}
		}
		placed[f.ID] = path
		if path == f.Path {
			continue
		}
		if taken := slices.ContainsFunc(now, func(o model.Folder) bool { return o.Path == path && o.ID != f.ID }); taken {
			// Graph has the folder already: the one made here gives way to it, with its mail.
			if err := s.store.AdoptFolder(ctx, f.ID, path); err != nil {
				return storeErr(err)
			}
			continue
		}
		if _, err := s.store.RepathFolders(ctx, account, map[model.FolderID]string{f.ID: path}, graphDelimiter); err != nil {
			return storeErr(err)
		}
	}
	return nil
}

// imapParent is the IMAP path of the folder's parent; false for a folder at the top, or at the
// top under the server's prefix for made folders.
func imapParent(f model.Folder, prefix string) (string, bool) {
	if f.Delimiter == "" {
		return "", false
	}
	if rest, ok := strings.CutPrefix(f.Path, prefix); ok && prefix != "" && !strings.Contains(rest, f.Delimiter) {
		return "", false
	}
	i := strings.LastIndex(f.Path, f.Delimiter)
	if i <= 0 {
		return "", false
	}
	return f.Path[:i], true
}

// match pairs each listed folder with the held folder it is: by Graph id, and on the first Graph
// sync by kind for a special folder and by path for any other. A held folder is matched once.
func (s *GraphSyncer) match(listed []listedFolder, known []model.Folder, byGraph map[string]model.Folder, first bool) []graphMatch {
	out := make([]graphMatch, len(listed))
	taken := map[model.FolderID]bool{}
	for i, f := range listed {
		out[i].listed = f
		if held, ok := byGraph[f.ID]; ok && !taken[held.ID] {
			out[i].held, out[i].found = held, true
			taken[held.ID] = true
		}
	}
	if !first {
		return out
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
			pick(i, func(k model.Folder) bool { return k.Path == f.path })
		}
	}
	return out
}

// dropFolder drops everything held from the folder but what the server never numbered, and
// tells it.
func (s *GraphSyncer) dropFolder(ctx context.Context, folder model.FolderID, uidValidity uint32) error {
	gone, err := heldIDs(ctx, s.store, folder, defaultIndexPage)
	if err != nil {
		return err
	}
	threads, err := s.store.ThreadsLeaving(ctx, gone)
	if err != nil {
		return storeErr(err)
	}
	if err := s.store.DropFolderMessages(ctx, folder, uidValidity); err != nil {
		return storeErr(err)
	}
	s.tell(Change{Folder: folder, Removed: gone, Threads: threads})
	return nil
}

// Inbox is the account's Inbox, its folders read first when the store has none.
func (s *GraphSyncer) Inbox(ctx context.Context) (model.Folder, error) {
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

// MessagesUnder is how many messages the folder at path and those under it hold here: Graph's
// own count is not asked for.
func (s *GraphSyncer) MessagesUnder(ctx context.Context, path, delimiter string) (int, error) {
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

// SyncFolder sends the queued changes first, as Syncer's does (the server's state then holds
// them), then brings the folder's sync window in step with Graph, a delta page at a time, each
// page a turn of its own and its link kept as it is reached, so a sync cut short goes on where it
// stopped. A delta link Graph refuses starts the folder over. Once the delta is through, the
// folder's held mail from before the window (brought in by older mail or a search) is refreshed
// by id. What the queue's run reports (RunActions) is returned once the folder is synced.
func (s *GraphSyncer) SyncFolder(ctx context.Context, folder model.FolderID) error {
	var refusal error
	if err := s.exclusive(ctx, func(ctx context.Context) error {
		var err error
		refusal, err = s.runQueue(ctx)
		return err
	}); err != nil {
		return err
	}
	restarted := false
	for range maxDeltaPages {
		if err := ctx.Err(); err != nil {
			return &SyncError{Kind: KindCancelled, Err: err}
		}
		var done bool
		err := s.exclusive(ctx, func(ctx context.Context) error {
			var err error
			done, err = s.deltaStep(ctx, folder, &restarted)
			return err
		})
		if err != nil {
			return err
		}
		if done {
			if err := s.exclusive(ctx, func(ctx context.Context) error { return s.mergeTwins(ctx, folder) }); err != nil {
				return err
			}
			s.openSigned(ctx)
			return refusal
		}
	}
	s.openSigned(ctx)
	return refusal
}

// deltaStep takes one delta page of the folder; true once the delta is through.
func (s *GraphSyncer) deltaStep(ctx context.Context, id model.FolderID, restarted *bool) (bool, error) {
	folder, err := s.folder(ctx, id)
	if err != nil {
		return false, err
	}
	gid, link, ok, err := s.store.GraphFolder(ctx, id)
	if err != nil {
		return false, storeErr(err)
	}
	if !ok {
		// A folder made here that Graph does not have yet: nothing to sync.
		return true, nil
	}
	c, err := s.client(ctx)
	if err != nil {
		return false, err
	}
	// A delta covers the window it began with. A wider one begins a delta again from its start,
	// once the delta on the old link has taken its round (what was removed meanwhile goes first),
	// nothing held dropped: what is held is matched by its Graph id. A narrower one keeps it.
	window, fresh := syncWindowDays(ctx, s.store, folder.Account), link == ""
	began, err := s.store.GraphDeltaDays(ctx, id)
	if err != nil {
		return false, storeErr(err)
	}
	if began == 0 {
		began = store.DefaultSyncWindowDays
	}
	page, err := c.MailDeltaPage(ctx, gid, s.now().Add(-days(window)), link)
	if errors.Is(err, graph.ErrDeltaExpired) && !*restarted {
		*restarted = true
		if err := s.dropFolder(ctx, id, graphUIDValidity); err != nil {
			return false, err
		}
		return false, storeErr(s.store.SetGraphFolder(ctx, id, gid, ""))
	}
	if err != nil {
		return false, s.mailErr(ctx, err)
	}
	if err := s.applyDelta(ctx, c, folder, gid, page); err != nil {
		return false, err
	}
	// The page is kept: its link is too, even when ctx ended while it was being kept; a delta's
	// first page keeps the window it began with beside it.
	next := cmp.Or(page.Next, page.Delta)
	if fresh {
		err = s.store.SetGraphDelta(context.WithoutCancel(ctx), id, gid, next, window)
	} else {
		err = s.store.SetGraphFolder(context.WithoutCancel(ctx), id, gid, next)
	}
	if err != nil {
		return false, storeErr(err)
	}
	if page.Delta == "" {
		return false, nil
	}
	if !fresh && began < window {
		return false, storeErr(s.store.SetGraphFolder(ctx, id, gid, ""))
	}
	return true, s.followOutside(ctx, c, folder, gid)
}

// applyDelta keeps a delta page: new messages stored, read and flag changes applied, removed
// ones gone. A message the page names both changed and removed is asked about: it goes when Graph
// has it in another folder or not at all, and stays otherwise.
func (s *GraphSyncer) applyDelta(ctx context.Context, c *graph.Client, folder model.Folder, gid string, page graph.MailDelta) error {
	removed := map[string]bool{}
	for _, id := range page.Removed {
		removed[id] = true
	}
	var both []string
	for _, m := range page.Changed {
		if removed[m.ID] {
			both = append(both, m.ID)
		}
	}
	if len(both) > 0 {
		state, missing, err := c.MailState(ctx, both)
		if err != nil {
			return s.mailErr(ctx, err)
		}
		for _, id := range both {
			// Gone only when Graph says so: missing (404), or in another folder. One it could not
			// answer about stays, its next sync tells.
			m, found := state[id]
			if !slices.Contains(missing, id) && (!found || m.FolderID == "" || m.FolderID == gid) {
				delete(removed, id)
			}
		}
	}
	changed := make([]graph.MailMessage, 0, len(page.Changed))
	for _, m := range page.Changed {
		if !removed[m.ID] {
			changed = append(changed, m)
		}
	}
	if err := s.takeMessages(ctx, c, folder, changed); err != nil {
		return err
	}
	gone := make([]string, 0, len(removed))
	for _, id := range page.Removed {
		if removed[id] {
			gone = append(gone, id)
		}
	}
	return s.removeGraph(ctx, folder.ID, gone)
}

// takeMessages applies the read and flag state of the messages held and stores the others.
func (s *GraphSyncer) takeMessages(ctx context.Context, c *graph.Client, folder model.Folder, messages []graph.MailMessage) error {
	var fresh []graph.MailMessage
	var changed []model.MessageID
	defer func() { s.tell(Change{Folder: folder.ID, Changed: changed}) }()
	byGraph, err := s.heldByGraph(ctx, folder.ID, messages)
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	var ids []model.MessageID
	states := map[model.MessageID]graph.MailMessage{}
	for _, m := range messages {
		if seen[m.ID] {
			continue
		}
		seen[m.ID] = true
		id, held := byGraph[m.ID]
		if !held {
			fresh = append(fresh, m)
			continue
		}
		ids, states[id] = append(ids, id), m
	}
	if changed, err = s.applyStates(ctx, ids, states); err != nil {
		return err
	}
	_, err = s.storeNew(ctx, c, folder, fresh, true)
	return err
}

// applyStates sets held messages' read and flag state as Graph has it, read in one read and
// written in one write (the phishing mark, which Graph does not carry, kept); it answers those that
// changed, in the order of ids.
func (s *GraphSyncer) applyStates(ctx context.Context, ids []model.MessageID, states map[model.MessageID]graph.MailMessage) ([]model.MessageID, error) {
	rows, err := s.store.FlagsOf(ctx, ids)
	if err != nil {
		return nil, storeErr(err)
	}
	var changed []model.MessageID
	writes := map[model.MessageID]store.FlagWrite{}
	for _, id := range ids {
		row, ok := rows[id] // not ok: gone meanwhile
		m := states[id]
		if _, twice := writes[id]; !ok || twice || row.Read == m.IsRead && row.Flagged == m.Flagged {
			continue
		}
		writes[id] = store.FlagWrite{Was: row, To: store.HeldFlags{Read: m.IsRead, Flagged: m.Flagged, Phishing: row.Phishing}}
		changed = append(changed, id)
	}
	return changed, storeErr(s.store.SetHeldFlags(ctx, writes))
}

// fresh is the messages the folder does not hold, each once.
func (s *GraphSyncer) fresh(ctx context.Context, folder model.FolderID, messages []graph.MailMessage) ([]graph.MailMessage, error) {
	byGraph, err := s.heldByGraph(ctx, folder, messages)
	if err != nil {
		return nil, err
	}
	var out []graph.MailMessage
	seen := map[string]bool{}
	for _, m := range messages {
		if seen[m.ID] {
			continue
		}
		seen[m.ID] = true
		if _, held := byGraph[m.ID]; !held {
			out = append(out, m)
		}
	}
	return out, nil
}

// heldByGraph is the messages of the folder held under the Graph ids of messages, in one read.
func (s *GraphSyncer) heldByGraph(ctx context.Context, folder model.FolderID, messages []graph.MailMessage) (map[string]model.MessageID, error) {
	gids := make([]string, 0, len(messages))
	for _, m := range messages {
		gids = append(gids, m.ID)
	}
	held, err := s.store.GraphMessages(ctx, folder, gids)
	return held, storeErr(err)
}

// storeNew stores messages the folder does not hold as rows, each numbered here, and tells them
// added (synced: by a sync of the folder). A row is built from the message's headers; one Graph
// has none for (a draft, a sent item) has headers made from its fields and joins the thread of a
// held message of its conversation. A row the server had not numbered with the same Message-ID
// is the message's.
func (s *GraphSyncer) storeNew(ctx context.Context, c *graph.Client, folder model.Folder, fresh []graph.MailMessage, synced bool) ([]model.MessageID, error) {
	if len(fresh) == 0 {
		return nil, nil
	}
	a := s.Account()
	b, err := buildRows(ctx, s.store, a, folder)
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(fresh))
	for _, m := range fresh {
		ids = append(ids, m.ID)
	}
	headers, err := c.MailHeaders(ctx, ids)
	if err != nil {
		return nil, s.mailErr(ctx, err)
	}
	conversations := map[string]model.ThreadID{}
	rows := make([]store.GraphRow, 0, len(fresh))
	var toOpen []string
	// The page's uids in one write, a run in the order of fresh.
	first, err := s.store.NextGraphUIDs(ctx, folder.ID, len(fresh))
	if err != nil {
		return nil, storeErr(err)
	}
	for i, m := range fresh {
		uid := first + uint32(i) // the run holds len(fresh)
		block, has := headers[m.ID]
		if !has {
			block = madeHeaders(ownersWhenNone(m, folder.Kind, a))
		}
		row := b.row(ctx, summary{UID: uid, IsRead: m.IsRead, IsFlagged: m.Flagged, Date: m.Received, Headers: block,
			Preview: m.Preview, HasPreview: true, Conversation: m.ConversationID})
		if isSigned(block) {
			// Graph counts the signature as an attachment: the body, fetched once the turn is over
			// (openSigned), tells whether the message has files of its own.
			if m.HasAttachments {
				toOpen = append(toOpen, m.ID)
			}
		} else {
			row.HasAttachment = row.HasAttachment || m.HasAttachments
		}
		// Graph gives no structure to see a calendar part in: its type says a meeting message,
		// held as an invitation until its body settles it, so the Inbox's get their body unopened.
		row.IsInvitation = row.IsInvitation || m.IsMeeting
		if conv := m.ConversationID; conv != "" {
			thread, known := conversations[conv]
			if !known && !has {
				if thread, known, err = s.store.ThreadOfConversation(ctx, a.ID, conv); err != nil {
					return nil, storeErr(err)
				}
			}
			if known && !has {
				row.Thread = thread
				if row.MessageIDHeader != "" {
					b.threads[row.MessageIDHeader] = thread
				}
			}
			if _, ok := conversations[conv]; !ok {
				conversations[conv] = row.Thread
			}
		}
		rows = append(rows, store.GraphRow{Row: row, GraphID: m.ID, Conversation: m.ConversationID})
	}
	marked := make([]*model.MessageRow, len(rows))
	for i := range rows {
		marked[i] = &rows[i].Row
	}
	markAwaiting(ctx, s.store, folder, s.now(), marked)
	// A row and its Graph id are kept together: a sync cut short never holds one without the other.
	stored, err := s.store.UpsertGraphMessages(ctx, folder.ID, rows)
	if err != nil {
		return nil, storeErr(err)
	}
	if s.afterRows != nil {
		s.afterRows()
	}
	if opened, err := s.store.GraphMessages(ctx, folder.ID, toOpen); err == nil {
		s.mu.Lock()
		for _, gid := range toOpen {
			if id, held := opened[gid]; held {
				s.toOpen = append(s.toOpen, id)
			}
		}
		s.mu.Unlock()
	}
	told := stored
	if synced {
		// A blocked sender's mail is moved before the rows are told: nothing announces it.
		plain := make([]model.MessageRow, 0, len(rows))
		received := make([]time.Time, 0, len(rows))
		for i, r := range rows {
			plain = append(plain, r.Row)
			received = append(received, fresh[i].Received)
		}
		told = s.blocks.sortStored(ctx, folder, stored, plain, received)
	}
	s.tell(Change{Folder: folder.ID, Added: told, Synced: synced})
	return stored, nil
}

// removeGraph removes the folder's messages held under the Graph ids, and tells it; an id not
// held is passed over.
func (s *GraphSyncer) removeGraph(ctx context.Context, folder model.FolderID, gids []string) error {
	held, err := s.store.GraphMessages(ctx, folder, gids)
	if err != nil {
		return storeErr(err)
	}
	var gone []model.MessageID
	for _, gid := range gids {
		if id, ok := held[gid]; ok && !slices.Contains(gone, id) {
			gone = append(gone, id)
		}
	}
	return s.removeIDs(ctx, folder, gone)
}

func (s *GraphSyncer) removeIDs(ctx context.Context, folder model.FolderID, gone []model.MessageID) error {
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

// followOutside refreshes the folder's held mail from before the window, which no delta covers:
// read and flag state applied, a message now in another folder moved there, one Graph has not
// removed. Each run follows the next maxOutsideWindow of it, from where the last run ended, and
// starts again from the newest once it has passed the oldest; a run that fails leaves its place.
func (s *GraphSyncer) followOutside(ctx context.Context, c *graph.Client, folder model.Folder, gid string) error {
	s.mu.Lock()
	after := s.outside[folder.ID]
	s.mu.Unlock()
	size := maxOutsideWindow
	if s.outsideSize > 0 {
		size = s.outsideSize
	}
	held, last, err := s.store.HeldOutsideWindow(ctx, folder.ID, s.now().Add(-syncWindow(ctx, s.store, folder.Account)), after, size)
	if err != nil {
		return storeErr(err)
	}
	if len(held) < size {
		last = store.HeldPlace{}
	}
	if err := s.followHeld(ctx, c, folder, gid, held); err != nil {
		return err
	}
	s.mu.Lock()
	if s.outside == nil {
		s.outside = map[model.FolderID]store.HeldPlace{}
	}
	s.outside[folder.ID] = last
	s.mu.Unlock()
	return nil
}

// followHeld refreshes held, the folder's held mail from before the window (followOutside).
func (s *GraphSyncer) followHeld(ctx context.Context, c *graph.Client, folder model.Folder, gid string, held []model.MessageID) error {
	if len(held) == 0 {
		return nil
	}
	of, err := s.store.GraphIDsOf(ctx, held)
	if err != nil {
		return storeErr(err)
	}
	byGraph := map[string]model.MessageID{}
	gids := make([]string, 0, len(held))
	for _, id := range held {
		if g, ok := of[id]; ok {
			byGraph[g] = id
			gids = append(gids, g)
		}
	}
	state, missing, err := c.MailState(ctx, gids)
	if err != nil {
		return s.mailErr(ctx, err)
	}
	var moved []string
	var here []model.MessageID
	states := map[model.MessageID]graph.MailMessage{}
	for _, g := range gids {
		m, ok := state[g]
		if !ok {
			continue
		}
		if m.FolderID != "" && m.FolderID != gid {
			moved = append(moved, g)
			continue
		}
		here, states[byGraph[g]] = append(here, byGraph[g]), m
	}
	changed, err := s.applyStates(ctx, here, states)
	if err != nil {
		return err
	}
	s.tell(Change{Folder: folder.ID, Changed: changed})
	if err := s.removeGraph(ctx, folder.ID, missing); err != nil {
		return err
	}
	if len(moved) == 0 {
		return nil
	}
	targets, err := s.foldersByGraph(ctx)
	if err != nil {
		return err
	}
	for _, g := range moved {
		if err := s.moveHere(ctx, folder.ID, targets[state[g].FolderID], byGraph[g], g, state[g]); err != nil {
			return err
		}
	}
	return nil
}

// foldersByGraph is the account's folders by their Graph ids.
func (s *GraphSyncer) foldersByGraph(ctx context.Context) (map[string]model.Folder, error) {
	folders, err := s.store.Folders(ctx, s.Account().ID)
	if err != nil {
		return nil, storeErr(err)
	}
	out := map[string]model.Folder{}
	for _, f := range folders {
		gid, _, ok, err := s.store.GraphFolder(ctx, f.ID)
		if err != nil {
			return nil, storeErr(err)
		}
		if ok {
			out[gid] = f
		}
	}
	return out, nil
}

// moveHere moves a held message Graph has in another folder to that folder's row, numbered
// there, its state as Graph has it; into a folder not held here it goes.
func (s *GraphSyncer) moveHere(ctx context.Context, from model.FolderID, to model.Folder, id model.MessageID, gid string, m graph.MailMessage) error {
	if to.ID == 0 {
		return s.removeIDs(ctx, from, []model.MessageID{id})
	}
	row, err := s.store.Message(ctx, id)
	if err != nil {
		return nil // gone meanwhile
	}
	threads, err := s.store.ThreadsLeaving(ctx, []model.MessageID{id})
	if err != nil {
		return storeErr(err)
	}
	uid, err := s.store.NextGraphUID(ctx, to.ID)
	if err != nil {
		return storeErr(err)
	}
	row.UID, row.IsRead, row.IsFlagged = uid, m.IsRead, m.Flagged
	stored, err := s.store.UpsertGraphMessages(ctx, to.ID, []store.GraphRow{{Row: row, GraphID: gid}})
	if err != nil {
		return storeErr(err)
	}
	s.tell(Change{Folder: from, Removed: []model.MessageID{id}, Threads: threads})
	s.tell(Change{Folder: to.ID, Added: stored})
	return nil
}

// ownersWhenNone is m with the account's address as its sender when Graph gives it none and it is
// the owner's own: a draft, or a message in Drafts or Sent.
func ownersWhenNone(m graph.MailMessage, kind model.FolderKind, a model.Account) graph.MailMessage {
	if m.From != nil && m.From.Email != "" {
		return m
	}
	if m.IsDraft || kind == model.FolderDrafts || kind == model.FolderSent {
		m.From = &graph.MailAddress{Name: a.DisplayName, Email: a.Email}
	}
	return m
}

// madeHeaders is a header block made from a message's fields, for one Graph has no headers for:
// From, To, Cc, Subject, Date and Message-ID, CR, LF and NUL taken out of every value.
func madeHeaders(m graph.MailMessage) []byte {
	var b strings.Builder
	line := func(name, value string) {
		if value = headerSafe(value); value != "" {
			b.WriteString(name + ": " + value + "\r\n")
		}
	}
	if m.From != nil {
		line("From", addressText(*m.From))
	}
	line("To", addressList(m.To))
	line("Cc", addressList(m.Cc))
	line("Subject", stdmime.QEncoding.Encode("utf-8", headerSafe(m.Subject)))
	if !m.Received.IsZero() {
		line("Date", m.Received.UTC().Format(time.RFC1123Z))
	}
	line("Message-ID", m.InternetMessageID)
	return []byte(b.String())
}

// headerSafe is s without CR, LF and NUL.
func headerSafe(s string) string {
	return strings.NewReplacer("\r", " ", "\n", " ", "\x00", "").Replace(s)
}

func addressText(a graph.MailAddress) string {
	if a.Email == "" {
		return ""
	}
	return (&netmail.Address{Name: headerSafe(a.Name), Address: headerSafe(a.Email)}).String()
}

func addressList(list []graph.MailAddress) string {
	parts := make([]string, 0, len(list))
	for _, a := range list {
		if t := addressText(a); t != "" {
			parts = append(parts, t)
		}
	}
	return strings.Join(parts, ", ")
}

// MARK: bodies, older mail, search

// FetchBody fetches and keeps a message's whole body, its MIME as Graph has it.
func (s *GraphSyncer) FetchBody(ctx context.Context, message model.MessageID) error {
	_, err := s.TakeBody(ctx, message)
	return err
}

// TakeBody is FetchBody with what it kept (nothing for a body held).
func (s *GraphSyncer) TakeBody(ctx context.Context, message model.MessageID) (kept, error) {
	return s.fetchBody(ctx, message, maxGraphBody)
}

// FetchAhead fetches ahead the bodies of ids one at a time (Graph gives one message's MIME per
// request), as prefetchBody does each, giving way between them.
func (s *GraphSyncer) FetchAhead(ctx context.Context, _ model.FolderID, ids []model.MessageID, ask aheadAsk) (int, error) {
	return aheadOneByOne(ctx, ids, ask, s.prefetchBody)
}

// prefetchBody is TakeBody of a message not opened, its body kept only when it is at most limit
// (errBodyTooLarge when over, its reading cut short there). Graph gives the MIME in one answer and
// documents no ranges of it, so the answer is read outside the account's turn (a message's
// immutable id names it whatever the turn does meanwhile): a command never waits for it. The
// body is kept in a turn.
func (s *GraphSyncer) prefetchBody(ctx context.Context, message model.MessageID, limit int) (kept, error) {
	limit = max(1, min(limit, maxGraphBody))
	row, err := s.store.Message(ctx, message)
	if err != nil {
		return kept{}, storeErr(err)
	}
	if row.Account != s.Account().ID {
		return kept{}, ErrNoSuchMessage
	}
	if row.HasBody {
		return kept{}, nil
	}
	gid, ok, err := s.store.GraphIDOf(ctx, message)
	if err != nil {
		return kept{}, storeErr(err)
	}
	if row.UID == 0 || !ok {
		return kept{}, ErrNotOnServer
	}
	s.mu.Lock()
	retired := s.retired
	s.mu.Unlock()
	if retired {
		return kept{}, graphClosed()
	}
	c, err := s.client(ctx)
	if err != nil {
		return kept{}, err
	}
	// Nobody waits for a body fetched ahead: spaced on a server that asked to wait.
	data, err := c.MailMIME(retry.Paced(ctx), gid, limit)
	if errors.Is(err, graph.ErrTooLarge) {
		return kept{}, errBodyTooLarge
	}
	if err != nil {
		return kept{}, s.mailErr(ctx, err)
	}
	var k kept
	err = s.exclusive(ctx, func(ctx context.Context) error {
		now, err := s.store.Message(ctx, message)
		if err != nil {
			return storeErr(err)
		}
		if now.HasBody {
			return nil
		}
		folder, err := s.store.Folder(ctx, now.Folder)
		if err != nil {
			return storeErr(err)
		}
		k, err = keepWholeAhead(ctx, s.store, s.protections, s.Account(), now, folder.Kind, data, aheadTell(s.tell))
		return err
	})
	return k, err
}

// fetchBody fetches and keeps the message's body, read up to limit.
func (s *GraphSyncer) fetchBody(ctx context.Context, message model.MessageID, limit int) (kept, error) {
	var k kept
	err := s.exclusive(ctx, func(ctx context.Context) error {
		row, err := s.store.Message(ctx, message)
		if err != nil {
			return storeErr(err)
		}
		account := s.Account()
		if row.Account != account.ID {
			return ErrNoSuchMessage
		}
		if row.HasBody {
			return nil
		}
		gid, ok, err := s.store.GraphIDOf(ctx, message)
		if err != nil {
			return storeErr(err)
		}
		if row.UID == 0 || !ok {
			return ErrNotOnServer
		}
		folder, err := s.store.Folder(ctx, row.Folder)
		if err != nil {
			return storeErr(err)
		}
		c, err := s.client(ctx)
		if err != nil {
			return err
		}
		data, err := c.MailMIME(ctx, gid, limit)
		if err != nil {
			return s.mailErr(ctx, err)
		}
		k, err = keepWhole(ctx, s.store, s.protections, account, row, folder.Kind, data, s.tell)
		return err
	})
	return k, err
}

// maxOpenSigned is the most new signed messages one sync, search or look for older mail fetches
// the bodies of; the rest wait for the next.
const maxOpenSigned = 10

// openSigned fetches the bodies of new signed messages Graph says carry attachments, as fetch
// ahead does (prefetchBody: read outside the account's turn, so an open, Older or a search never
// waits for one), so the list's paperclip is their own files: Graph counts the signature. At best:
// a body that cannot be had leaves the row as its headers say until it is read.
func (s *GraphSyncer) openSigned(ctx context.Context) {
	s.mu.Lock()
	ids := s.toOpen[:min(len(s.toOpen), maxOpenSigned)]
	s.toOpen = slices.Clone(s.toOpen[len(ids):])
	s.mu.Unlock()
	for _, id := range ids {
		if ctx.Err() != nil {
			return
		}
		// Kept, a body that changed what the list shows tells it (keepWholeAhead).
		_, _ = s.prefetchBody(ctx, id, maxGraphBody)
	}
}

// mergeTwins lets go, once a run, of the folder's messages held a second time under Graph's
// regular id (as a search kept them before it asked for immutable ids): a message the folder also
// holds under the immutable id Graph gives for it. At best: Graph not answering leaves them for
// the next sync, which it does not hold up.
func (s *GraphSyncer) mergeTwins(ctx context.Context, folder model.FolderID) error {
	s.mu.Lock()
	done := s.twinsChecked[folder]
	s.mu.Unlock()
	if done {
		return nil
	}
	twins, err := s.store.GraphTwins(ctx, folder, maxTwins)
	if err != nil {
		return storeErr(err)
	}
	if len(twins) > 0 {
		c, err := s.client(ctx)
		if err != nil {
			return nil
		}
		gids := make([]string, 0, len(twins))
		held := map[string]bool{}
		for _, t := range twins {
			gids = append(gids, t.GraphID)
			held[t.GraphID] = true
		}
		immutable, err := c.ImmutableIDs(ctx, gids)
		if err != nil {
			return nil
		}
		var gone []model.MessageID
		for _, t := range twins {
			if id, ok := immutable[t.GraphID]; ok && id != t.GraphID && held[id] {
				gone = append(gone, t.Message)
			}
		}
		if err := s.removeIDs(ctx, folder, gone); err != nil {
			return err
		}
	}
	s.mu.Lock()
	if s.twinsChecked == nil {
		s.twinsChecked = map[model.FolderID]bool{}
	}
	s.twinsChecked[folder] = true
	s.mu.Unlock()
	return nil
}

// maxTwins is the most messages held under one Message-ID a folder's mergeTwins looks up.
const maxTwins = 200

// isSigned is whether the headers are a signed message's (multipart/signed).
func isSigned(headers []byte) bool {
	parsed, err := mime.ParseHeaders(headers, mime.DefaultLimits())
	if err != nil {
		return false
	}
	for _, h := range parsed.RawHeaders {
		if strings.EqualFold(h.Name, "content-type") {
			value, _ := mime.StructuredField(h.Value)
			return strings.EqualFold(value, "multipart/signed")
		}
	}
	return false
}

// FetchNewInvitations fetches the bodies of the Inbox's invitations held without one.
func (s *GraphSyncer) FetchNewInvitations(ctx context.Context, folder model.FolderID) error {
	return fetchNewInvitations(ctx, s.store, s.Account().ID, folder, s.FetchBody)
}

// Older brings in the folder's mail from before what is held, newest first, at least atLeast
// messages (at most maxOlderBatch) while there are; whether older mail is left on the server.
//
// The listing asks for mail received at or before the cursor (HeldSince), so messages sharing its
// second that the last batch had no room for are not skipped; what is held already is passed over,
// page by page, until the batch is full. The cursor moves only to a received time listed: a
// message with none (zero) never moves it, and the next call passes over what it brought in. A
// call that brings in nothing (all it listed held) moves the cursor back past what it listed, and
// one whose pages ran out moves it at least that far, so asking ends: it does not rest on each
// call bringing in a message.
func (s *GraphSyncer) Older(ctx context.Context, id model.FolderID, atLeast int) (bool, error) {
	var more bool
	err := s.exclusive(ctx, func(ctx context.Context) error {
		folder, err := s.folder(ctx, id)
		if err != nil {
			return err
		}
		gid, _, ok, err := s.store.GraphFolder(ctx, id)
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
		var picked []graph.MailMessage
		var listed time.Time
		seen := map[string]bool{}
		// A page has room for the batch, one more to tell whether more is left, and some held
		// messages at the cursor's second, so one request is the usual look.
		size := n + 1 + max(1, n/4)
		ended, err := c.MailOlder(ctx, gid, end, true, size, func(page []graph.MailMessage) (bool, error) {
			fresh, err := s.fresh(ctx, id, page)
			if err != nil {
				return false, err
			}
			for _, m := range page {
				if !m.Received.IsZero() && !m.Received.After(end) {
					listed = m.Received
				}
			}
			for _, m := range fresh {
				if seen[m.ID] {
					continue
				}
				seen[m.ID] = true
				if len(picked) == n {
					more = true
					return false, nil
				}
				picked = append(picked, m)
			}
			return true, nil
		})
		if err != nil {
			return s.mailErr(ctx, err)
		}
		if _, err := s.storeNew(ctx, c, folder, picked, false); err != nil {
			return err
		}
		if !more && ended {
			return storeErr(s.store.SetHeldSince(ctx, id, allHeld))
		}
		cutShort := !more
		more = true
		return storeErr(s.store.SetHeldSince(ctx, id, olderCursor(end, picked, listed, cutShort)))
	})
	s.openSigned(ctx)
	return more, err
}

// olderCursor is where the next look for older mail starts, at or before end: the oldest received
// time of the messages brought in; with none dated, end; with none brought in at all (every listed
// message held, the listing cut short), the oldest time listed, or just before end when that is
// end itself. A listing cut short (its pages ran out before the batch was full) moves it to the
// oldest time listed too when that is older: what was listed down to there is held.
func olderCursor(end time.Time, picked []graph.MailMessage, listed time.Time, cutShort bool) time.Time {
	if len(picked) == 0 {
		if !listed.IsZero() && listed.Before(end) {
			return listed
		}
		return end.Add(-time.Second)
	}
	cursor := end
	for _, m := range picked {
		if !m.Received.IsZero() && m.Received.Before(cursor) {
			cursor = m.Received
		}
	}
	if cutShort && !listed.IsZero() && listed.Before(cursor) {
		cursor = listed
	}
	return cursor
}

// kql is the KQL searches a folder is asked for q: its words, subject words and days (two days
// wider, as IMAP's), and per person one for each of the directions asked. Unread and flagged are
// not in KQL: the messages found are filtered by them (keeps).
func (q ServerQuery) kql() []string {
	if !q.asks() {
		return nil
	}
	quoted := func(v string) string { return `"` + strings.ReplaceAll(v, `"`, "") + `"` }
	var terms []string
	for _, w := range nonEmpty(q.Words) {
		terms = append(terms, quoted(w))
	}
	for _, w := range words(q.Subject) {
		terms = append(terms, "subject:"+quoted(w))
	}
	if !q.After.IsZero() {
		terms = append(terms, "received>="+q.After.AddDate(0, 0, -2).Format(time.DateOnly))
	}
	if !q.Before.IsZero() {
		terms = append(terms, "received<"+q.Before.AddDate(0, 0, 2).Format(time.DateOnly))
	}
	base := strings.Join(terms, " ")
	addresses := q.addresses()
	if len(addresses) == 0 {
		if base == "" {
			// Only unread or flagged: nothing KQL can ask.
			return nil
		}
		return []string{base}
	}
	with := func(key, a string) string {
		return strings.TrimSpace(base + " " + key + ":" + quoted(a))
	}
	var out []string
	for _, a := range addresses {
		switch q.Direction {
		case DirectionFrom:
			out = append(out, with("from", a))
		case DirectionTo:
			out = append(out, with("to", a), with("cc", a))
		default:
			out = append(out, with("from", a), with("to", a), with("cc", a))
		}
	}
	return out
}

// keeps is whether m is as q's unread and flagged ask, which KQL cannot say.
func (q ServerQuery) keeps(m graph.MailMessage) bool {
	return (q.Unread == nil || m.IsRead != *q.Unread) && (q.Flagged == nil || m.Flagged == *q.Flagged)
}

// byState is the folder's messages Graph lists by q's read and flag state alone: a search with
// nothing KQL can ask.
func (q ServerQuery) byState(ctx context.Context, c *graph.Client, gid string, limit int) ([]graph.MailMessage, error) {
	var read *bool
	if q.Unread != nil {
		read = new(!*q.Unread)
	}
	return c.MailByState(ctx, gid, read, q.Flagged, limit)
}

// SearchServer searches the account's mail folders on Graph for q and brings in up to limit
// matches it did not hold, each folder's newest first. It returns their ids. A search only of
// read or flag state lists each folder by them, which KQL cannot ask.
func (s *GraphSyncer) SearchServer(ctx context.Context, q ServerQuery, limit int) ([]model.MessageID, error) {
	searches := q.kql()
	onlyState := len(searches) == 0 && (q.Unread != nil || q.Flagged != nil)
	if len(searches) == 0 && !onlyState || limit <= 0 {
		return nil, nil
	}
	var found []model.MessageID
	err := s.exclusive(ctx, func(ctx context.Context) error {
		found = nil
		c, err := s.client(ctx)
		if err != nil {
			return err
		}
		all, err := s.store.Folders(ctx, s.Account().ID)
		if err != nil {
			return storeErr(err)
		}
		var folders []model.Folder
		for _, f := range all {
			if slices.Contains(searchedKinds, f.Kind) && (len(q.Folders) == 0 || slices.Contains(q.Folders, f.ID)) {
				folders = append(folders, f)
			}
		}
		for _, f := range folders[:min(len(folders), maxFolders)] {
			if len(found) >= limit {
				break
			}
			gid, _, ok, err := s.store.GraphFolder(ctx, f.ID)
			if err != nil {
				return storeErr(err)
			}
			if !ok {
				continue
			}
			var hits []graph.MailMessage
			if onlyState {
				got, err := q.byState(ctx, c, gid, limit)
				if err != nil {
					return s.mailErr(ctx, err)
				}
				hits = got
			}
			for _, kql := range searches {
				got, err := c.MailSearch(ctx, gid, kql, limit)
				if err != nil {
					return s.mailErr(ctx, err)
				}
				for _, m := range got {
					if q.keeps(m) {
						hits = append(hits, m)
					}
				}
			}
			slices.SortStableFunc(hits, func(a, b graph.MailMessage) int { return b.Received.Compare(a.Received) })
			fresh, err := s.fresh(ctx, f.ID, hits)
			if err != nil {
				return err
			}
			ids, err := s.storeNew(ctx, c, f, fresh[:min(len(fresh), limit-len(found))], false)
			if err != nil {
				return err
			}
			found = append(found, ids...)
		}
		return nil
	})
	s.openSigned(ctx)
	return found, err
}

// ForgetFound lets go of messages a server search brought in, as Syncer's does.
func (s *GraphSyncer) ForgetFound(ctx context.Context, ids []model.MessageID) ([]model.MessageID, error) {
	var gone []model.MessageID
	err := s.exclusive(ctx, func(ctx context.Context) error {
		var err error
		gone, err = forgetFound(ctx, s.store, s.Account().ID, s.now(), s.tell, ids)
		return err
	})
	return gone, err
}

// MARK: keeping up

// Idle waits out the idle timeout (or ctx) and reports no change: Graph has no IDLE, so new mail
// comes by polling and push. A send whose answer was lost ends it sooner, as its wait ends, so the
// queue that runs next tries it then.
func (s *GraphSyncer) Idle(ctx context.Context, _ model.FolderID) (bool, error) {
	s.mu.Lock()
	retired := s.retired
	s.mu.Unlock()
	if retired {
		return false, graphClosed()
	}
	wait := s.idleTimeout
	if due, ok, err := s.lostSendDue(ctx); err != nil {
		return false, err
	} else if ok {
		wait = min(wait, due)
	}
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
	return false, nil
}

// lostSendDue is how long until the first of the account's sends whose answer was lost is tried
// again; false when none waits ahead. One whose wait is over already was tried by the run before
// this wait, or waits behind another change, and wakes nothing (no loop).
func (s *GraphSyncer) lostSendDue(ctx context.Context) (time.Duration, bool, error) {
	pending, err := s.store.Pending(ctx, s.Account().ID, maxPending)
	if err != nil {
		return 0, false, storeErr(err)
	}
	now := s.now()
	var first time.Duration
	found := false
	for _, p := range pending {
		if p.Action.Kind != model.ActionSend || p.AnswerLost.IsZero() {
			continue
		}
		if due := p.AnswerLost.Add(answerLostWait).Sub(now); due > 0 && (!found || due < first) {
			first, found = due, true
		}
	}
	return first, found, nil
}

// ServerID is nothing: it is IMAP's ID command, which Graph has no counterpart of.
func (s *GraphSyncer) ServerID(context.Context) (map[string]string, error) { return nil, nil }
