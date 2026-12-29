// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/outwright/outwright-engine/adapters/graph"
	"github.com/outwright/outwright-engine/adapters/imap"
	"github.com/outwright/outwright-engine/adapters/jmap"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/failure"
	"github.com/outwright/outwright-engine/store"
)

// The owner's folder changes, carried to the server in order with the other changes
// (Sources/OutwrightSync/ActionRunner+Folders.swift). An account's folder changes reach the server
// in the order made: one behind a change that waits waits too, and one under a folder whose create
// was refused is refused with it.

// errFolderWaits is a delete that waits for an earlier change to mail in its folders.
var errFolderWaits = &SyncError{Kind: KindIMAP, Err: &imap.Error{Kind: imap.KindUnavailable}}

// rewind is the folders as the server has them before queue runs: a rename still queued is undone
// here and a folder whose delete is queued is back, so a change queued before either finds the
// server's folder.
func (r *runner) rewind(queue []store.PendingAction) {
	for _, p := range slices.Backward(queue) {
		switch a := p.Action; a.Kind {
		case model.ActionRenameFolder:
			r.repath(a.To, a.From)
		case model.ActionDeleteFolder:
			for _, held := range a.Paths {
				if _, ok := r.folderByID(held.ID); !ok {
					r.folders = append(r.folders, model.Folder{ID: held.ID, Account: r.account.ID, Path: held.Path, Name: held.Path,
						Kind: model.FolderOther, UIDValidity: held.UIDValidity, Delimiter: r.delimiter()})
				}
			}
		}
	}
}

// repath gives the folder at from, and each under it, the start to: the runner's folders, and the
// paths ops keeps of its own.
func (r *runner) repath(from, to string) {
	for i, f := range r.folders {
		if rest, ok := remainder(f.Path, from, f.Delimiter); ok {
			r.folders[i].Path = to + rest
		}
	}
	if f, ok := r.ops.(pathFollower); ok {
		f.repath(from, to)
	}
}

// delimiter is the Inbox's delimiter, else `/`.
func (r *runner) delimiter() string {
	if inbox, ok := r.folderOfKind(model.FolderInbox); ok && inbox.Delimiter != "" {
		return inbox.Delimiter
	}
	return "/"
}

// runFolderChange runs the account's folder change. One the server refuses for good, or keeps
// refusing past maxAttempts tries (a minute apart; an hour for the server's own failure), is undone
// here and completed, and returned as the refusal; one it can't take now waits (so does what acts
// in its folders) and is returned as the refusal, a passing refusal never counted against it; a
// broken connection is err.
func (r *runner) runFolderChange(p store.PendingAction) (refusal, err error) {
	if r.folderHeld {
		r.markStuck(p.Action.Folder)
		return nil, nil
	}
	if r.underUnmade(p.Action) || r.parentGone(p.Action) {
		return r.refuseFolder(p, false, false)
	}
	if p.Action.Kind == model.ActionDeleteFolder &&
		slices.ContainsFunc(p.Action.Paths, func(f model.FolderPath) bool { return r.givenUpIn[f.ID] }) {
		return r.refuseFolder(p, true, true)
	}
	err = r.performFolder(p)
	if err == nil {
		if err := r.s.store.Complete(r.ctx, p.ID); err != nil {
			return nil, storeErr(err)
		}
		r.tellFolderDone(p.Action)
		return nil, nil
	}
	if breaks(err) || errors.Is(err, ErrCancelled) || errors.Is(err, errStopped) || errors.Is(err, ErrNeedsSignIn) {
		return nil, err
	}
	if forGood(err) {
		return r.refuseFolder(p, false, true)
	}
	if !passing(err) {
		gap := time.Minute
		if serverFailure(err) {
			gap = time.Hour
		}
		attempts, ferr := r.s.store.NoteSpacedTry(r.ctx, p.ID, r.now, gap, asSync(err).Code())
		if ferr != nil && !errors.Is(ferr, store.ErrNoSuchAction) {
			return nil, storeErr(ferr)
		}
		if attempts >= maxAttempts {
			return r.refuseFolder(p, true, true)
		}
	}
	r.markStuck(p.Action.Folder)
	r.folderHeld = true
	return err, nil
}

// underUnmade is whether a folder change acts at or under a folder whose create was refused in
// this run: the folder it makes or renames, or where a rename takes it.
func (r *runner) underUnmade(a model.Action) bool {
	if len(r.unmade) == 0 {
		return false
	}
	var paths []string
	switch a.Kind {
	case model.ActionCreateFolder:
		if f, ok := r.folderByID(a.Folder); ok {
			paths = append(paths, f.Path)
		} else if f, err := r.s.store.Folder(r.ctx, a.Folder); err == nil {
			paths = append(paths, f.Path)
		}
	case model.ActionRenameFolder:
		paths = append(paths, a.From, a.To)
	}
	delimiter := r.delimiter()
	for _, path := range paths {
		for _, top := range r.unmade {
			if _, under := remainder(path, top, delimiter); under {
				return true
			}
		}
	}
	return false
}

// parentGone is whether a folder to make is under a folder no longer held: one whose own create
// was refused and undone in an earlier run (the daemon stopped before this one), whose refusal the
// owner was told then. The server is never asked to make it under a parent it lacks.
func (r *runner) parentGone(a model.Action) bool {
	if a.Kind != model.ActionCreateFolder {
		return false
	}
	f, ok := r.folderByID(a.Folder)
	if !ok {
		return false
	}
	delimiter := r.delimiter()
	i := strings.LastIndex(f.Path, delimiter)
	if delimiter == "" || i <= 0 {
		return false
	}
	parent := f.Path[:i]
	// The server's personal namespace (Personal/, INBOX.) is no folder of its own.
	held, ok, err := r.s.store.AccountSetting(r.ctx, r.account.ID, store.SettingFolderPrefix)
	if err != nil {
		return false
	}
	var prefix string
	if ok && json.Unmarshal([]byte(held), &prefix) == nil && strings.EqualFold(parent+delimiter, prefix) {
		return false
	}
	return !slices.ContainsFunc(r.folders, func(g model.Folder) bool { return strings.EqualFold(g.Path, parent) })
}

// forGood is a refusal no try would mend: a NO (but one the server marks as for now: in use, over
// quota, a limit reached), a BAD, or a folder the server says isn't there; over Graph, a refusal the
// same request would meet again (a 4xx but a throttle, a timeout, 401 or 403); over JMAP, a method
// or a SetError the server would answer again.
func forGood(err error) bool {
	if passing(err) {
		return false
	}
	var ge *graph.Error
	if errors.As(err, &ge) {
		switch ge.Kind {
		case graph.KindUnauthorized, graph.KindForbidden, graph.KindToken:
			return false
		}
		return !failure.Of(ge).Retryable()
	}
	var me *jmap.MethodError
	if errors.As(err, &me) {
		return !failure.Of(me).Retryable()
	}
	var ie *imap.Error
	if !errors.As(err, &ie) {
		return false
	}
	if ie.Kind == imap.KindNo && imap.IsTemporary(err) {
		return false
	}
	return ie.Kind == imap.KindNo || ie.Kind == imap.KindBad || ie.Kind == imap.KindFolderMissing
}

// passing is a refusal the server marked as of the moment: the server asking to come back later
// (failure.AsksToWait: IMAP's NO [UNAVAILABLE], [LIMIT] or [INUSE], an HTTP 429 or 503 from Graph
// or JMAP), Graph's timeout (408), and JMAP's serverUnavailable. It never counts against a queued
// change, which waits for the server.
func passing(err error) bool {
	if failure.AsksToWait(err, true) {
		return true
	}
	var ge *graph.Error
	if errors.As(err, &ge) {
		return ge.Kind == graph.KindStatus && ge.Status == http.StatusRequestTimeout
	}
	var me *jmap.MethodError
	return errors.As(err, &me) && me.Type == "serverUnavailable"
}

// serverFailure is the server's own failure, which may be lasting: IMAP's NO [SERVERBUG] (Dovecot's
// for a maildir it may not write), Graph's other 5xx. It counts against a folder change at most
// once an hour, so the change is undone in the end and the account's later ones go on.
func serverFailure(err error) bool {
	var ge *graph.Error
	if errors.As(err, &ge) {
		return ge.Kind == graph.KindStatus && ge.Status >= 500
	}
	var ie *imap.Error
	return errors.As(err, &ie) && ie.Kind == imap.KindUnavailable && ie.Code == "SERVERBUG"
}

// markStuck has the folder and every folder under it wait, and what acts in them.
func (r *runner) markStuck(id model.FolderID) {
	if r.stuck == nil {
		r.stuck = map[model.FolderID]bool{}
	}
	r.stuck[id] = true
	top, ok := r.folderByID(id)
	if !ok {
		return
	}
	for _, f := range r.folders {
		if _, under := remainder(f.Path, top.Path, f.Delimiter); under {
			r.stuck[f.ID] = true
		}
	}
}

// waitsOnStuckFolder is whether a message change acts in a folder whose change waits.
func (r *runner) waitsOnStuckFolder(p store.PendingAction) bool {
	if len(r.stuck) == 0 {
		return false
	}
	if r.stuck[p.SourceFolder] {
		return true
	}
	switch p.Action.Kind {
	case model.ActionMoveTo:
		return r.stuck[p.Action.ToFolder]
	case model.ActionMove:
		f, ok := r.folderOfKind(p.Action.ToKind)
		return ok && r.stuck[f.ID]
	}
	return false
}

// tellFolderDone tells the clients a folder change reached the server: the folder it made, renamed
// or moved as changed, or the folder it deleted as removed.
func (r *runner) tellFolderDone(a model.Action) {
	tell := r.s.folders
	if tell == nil {
		return
	}
	if a.Kind == model.ActionDeleteFolder {
		tell(nil, nil, []model.FolderID{a.Folder})
		return
	}
	tell(nil, []model.FolderID{a.Folder}, nil)
}

// refuseFolder undoes a folder change here, completes it, keeps its refusal for the owner when
// kept (gaveUp: it never reached the server; not kept: it goes with the refused folder above it,
// whose refusal the owner is told) and tells the folders it put back; it answers the refusal.
func (r *runner) refuseFolder(p store.PendingAction, gaveUp, kept bool) (error, error) {
	st, a := r.s.store, p.Action
	told := &store.FolderRefusal{Change: p.ID, Account: r.account.ID, GaveUp: gaveUp}
	keep := told
	if !kept {
		keep = nil
	}
	var added, changed, removed []model.FolderID
	switch a.Kind {
	case model.ActionCreateFolder:
		if f, ok := r.folderByID(a.Folder); ok {
			told.Name = f.Name
		} else if f, err := st.Folder(r.ctx, a.Folder); err == nil {
			told.Name = f.Name
		}
		if f, ok := r.folderByID(a.Folder); ok {
			r.unmade = append(r.unmade, f.Path)
		}
		if err := st.UndoFolderCreate(r.ctx, a.Folder, p.ID, keep); err != nil {
			return nil, storeErr(err)
		}
		r.folders = slices.DeleteFunc(r.folders, func(f model.Folder) bool { return f.ID == a.Folder })
		removed = []model.FolderID{a.Folder}
	case model.ActionRenameFolder:
		told.Name = lastName(a.To, r.delimiter())
		if err := st.UndoFolderRename(r.ctx, a.Folder, a.From, a.To, lastName(a.From, r.delimiter()), p.ID, keep); err != nil {
			return nil, storeErr(err)
		}
		changed = []model.FolderID{a.Folder}
	case model.ActionDeleteFolder:
		// Back as it was, so a change still queued for mail in it keeps finding it; what the
		// server already deleted stays gone.
		var back []model.FolderPath
		names := map[model.FolderID]string{}
		for _, held := range a.Paths {
			if !r.deletedPaths[held.Path] {
				back = append(back, held)
				added = append(added, held.ID)
				names[held.ID] = lastName(held.Path, r.delimiter())
			}
		}
		if len(a.Paths) > 0 {
			told.Name = lastName(a.Paths[0].Path, r.delimiter())
		}
		if err := st.RestoreFolders(r.ctx, r.account.ID, back, names, p.ID, keep); err != nil {
			return nil, storeErr(err)
		}
	}
	if tell := r.s.folders; tell != nil {
		tell(added, changed, removed)
	}
	refusal := &SyncError{Kind: KindFolderChangeRefused}
	if kept {
		r.noteGivenUp(refusal)
	}
	return refusal, nil
}

// lastName is the decoded last part of a path.
func lastName(path, delimiter string) string {
	last := path
	if i := strings.LastIndex(path, delimiter); delimiter != "" && i >= 0 {
		last = path[i+len(delimiter):]
	}
	if name, ok := imap.DecodeUTF7(last); ok {
		return name
	}
	return last
}

func (r *runner) performFolder(p store.PendingAction) error {
	switch a := p.Action; a.Kind {
	case model.ActionCreateFolder:
		f, ok := r.folderByID(a.Folder)
		if !ok {
			// Made after this runner read the folders: read it now.
			made, err := r.s.store.Folder(r.ctx, a.Folder)
			if errors.Is(err, store.ErrNoSuchFolder) {
				return nil
			}
			if err != nil {
				return storeErr(err)
			}
			r.folders, f = append(r.folders, made), made
		}
		return r.ops.createFolder(f)
	case model.ActionRenameFolder:
		return r.ops.renameFolder(a.From, a.To)
	case model.ActionDeleteFolder:
		return r.deleteOnServer(p)
	}
	return nil
}

// deleteOnServer deletes the folder and every folder the server has under it, deepest first,
// after any change queued earlier for mail in them.
func (r *runner) deleteOnServer(p store.PendingAction) error {
	paths := p.Action.Paths
	if len(paths) == 0 {
		return nil
	}
	doomed := map[model.FolderID]bool{}
	for _, held := range paths {
		doomed[held.ID] = true
	}
	for _, other := range r.queue {
		if other.ID < p.ID && doomed[other.SourceFolder] && !other.Action.IsFolderChange() {
			return errFolderWaits
		}
	}
	deleted, err := r.ops.deleteFolder(paths)
	if len(deleted) > 0 && r.deletedPaths == nil {
		r.deletedPaths = map[string]bool{}
	}
	for _, path := range deleted {
		r.deletedPaths[path] = true
	}
	if err != nil {
		return err
	}
	r.folders = slices.DeleteFunc(r.folders, func(f model.Folder) bool { return doomed[f.ID] })
	return nil
}
