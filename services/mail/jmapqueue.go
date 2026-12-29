// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/outwright/outwright-engine/adapters/jmap"
	"github.com/outwright/outwright-engine/adapters/mime"
	"github.com/outwright/outwright-engine/adapters/retry"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/store"
)

// The queue of pending changes over JMAP: read, flagged, a report, moved and deleted by Email/set;
// a draft saved and the owner's copy of a sent mail filed in Sent by blob upload and Email/import;
// folders made, renamed, moved and deleted by Mailbox/set. Each is safe to make twice: a patch
// sets a keyword or a mailbox rather than toggling it, an Email already gone is done with, and a
// copy already filed is not filed again. Sending is SMTP submission, as over IMAP.

// RunActions sends the queued changes in order, as Syncer's does. Nothing queued asks JMAP
// nothing.
func (s *JMAPSyncer) RunActions(ctx context.Context) error {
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

// runQueue runs the account's queue over JMAP: the first refusal, or an error that ended the run.
func (s *JMAPSyncer) runQueue(ctx context.Context) (refusal error, err error) {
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
	if err := s.matchQueued(ctx, c); err != nil {
		return nil, err
	}
	return runPending(ctx, s.store, a.ID, func() (*runner, error) {
		r, err := newRunner(ctx, s.host(), a, s.now(), s.isCurrent)
		if err != nil {
			return nil, err
		}
		r.ops = &jmapOps{r: r, s: s, c: c}
		return r, nil
	})
}

// matchQueued matches what changes queued under IMAP name before they run (the account moved, and
// IMAP no longer answered to take them): the folders first when they are not, then each folder a
// change was queued from that is not in step yet, so the change finds its message's Email.
func (s *JMAPSyncer) matchQueued(ctx context.Context, c *jmap.Client) error {
	pending, err := s.store.Pending(ctx, s.Account().ID, maxPending)
	if err != nil {
		return storeErr(err)
	}
	var folders []model.FolderID
	for _, p := range pending {
		if p.Action.IsFolderChange() || p.SourceFolder == 0 || slices.Contains(folders, p.SourceFolder) {
			continue
		}
		if _, _, ok, err := s.store.JMAPIDOf(ctx, p.Action.Message); err != nil {
			return storeErr(err)
		} else if !ok && p.SourceGraph == "" {
			folders = append(folders, p.SourceFolder)
		}
	}
	listed := false
	for _, f := range folders {
		_, _, ok, err := s.store.JMAPFolder(ctx, f)
		if err != nil {
			return storeErr(err)
		}
		if !ok && !listed {
			listed = true
			boxes, _, err := c.Mailboxes(ctx)
			if err != nil {
				return s.err(err)
			}
			if err := s.refreshFolders(ctx, jmapFolders(boxes, s.reserved)); err != nil {
				return err
			}
			_, _, ok, err = s.store.JMAPFolder(ctx, f)
			if err != nil {
				return storeErr(err)
			}
		}
		// The folder brought in step (by its window while a message of it is not matched yet), so
		// the change finds its message's Email.
		if ok {
			if err := s.bringIn(ctx, f); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *JMAPSyncer) host() *queueHost {
	return &queueHost{lock: s.lock, store: s.store, accounts: s.accounts, protections: s.protections, journal: s.journal,
		changes: s.changes, held: s.held, folders: s.folders, smtpWaits: s.smtpWaits, sendHold: s.sendHold}
}

// jmapOps is serverOps over JMAP. A message is found by the Email id its row has, else the one it
// had when its change was queued.
type jmapOps struct {
	r *runner
	s *JMAPSyncer
	c *jmap.Client
	// listed is the server's mailboxes with their paths as last read in this run, nil until read
	// or after a folder change.
	listed []jmapListed
}

// err is a JMAP call's error as the runner reads it.
func (o *jmapOps) err(err error) error { return o.s.err(err) }

// message is the message's Email id; false when it has none. A message the server numbered (held
// from IMAP, the account moved) not matched to its Email yet has the change wait for the match
// (the runner's waiting): it is never taken as done without reaching the server.
func (o *jmapOps) message(p store.PendingAction, id model.MessageID) (string, bool, error) {
	jmapID, _, ok, err := o.r.s.store.JMAPIDOf(o.r.ctx, id)
	if err != nil {
		return "", false, storeErr(err)
	}
	if ok {
		return jmapID, true, nil
	}
	if p.SourceGraph != "" {
		return p.SourceGraph, true, nil
	}
	row, held, err := o.r.row(id)
	if err != nil {
		return "", false, err
	}
	if held && (row.UID > 0 || p.SourceUID > 0) {
		o.r.waiting = true
	}
	if !held && p.SourceMessageID != "" {
		// Its row went here (a delete for good queued under IMAP): the Message-ID it was queued
		// with finds its Email in the folder it was in; none there, the server has it no more.
		box, _, known, err := o.r.s.store.JMAPFolder(o.r.ctx, p.SourceFolder)
		if err != nil || !known {
			return "", false, storeErr(err)
		}
		return o.withMessageID(bareMessageID(p.SourceMessageID), box)
	}
	return "", false, nil
}

// patch changes an Email's keywords and mailboxes: true when it is done with (an Email the server
// no longer has counts), else the refusal.
func (o *jmapOps) patch(jmapID string, u jmap.EmailUpdate) (bool, error) {
	r, err := o.c.SetEmails(o.r.ctx, map[string]jmap.EmailUpdate{jmapID: u}, nil)
	if err != nil {
		return false, o.err(err)
	}
	return setDone(jmapID, r.NotUpdated)
}

// setDone is a /set's answer for one id: done when it was not refused, or refused as notFound.
func setDone(id string, refused map[string]string) (bool, error) {
	kind, was := refused[id]
	if !was || kind == "notFound" {
		return true, nil
	}
	return false, &SyncError{Kind: KindJMAP, Err: &jmap.MethodError{Type: kind}}
}

func (o *jmapOps) setFlag(p store.PendingAction, id model.MessageID, kind model.ActionKind, set bool) (bool, error) {
	jmapID, ok, err := o.message(p, id)
	if err != nil || !ok {
		return err == nil && !o.r.waiting, err
	}
	keyword := "$seen"
	if kind == model.ActionSetFlagged {
		keyword = "$flagged"
	}
	return o.patch(jmapID, jmap.EmailUpdate{Keywords: map[string]bool{keyword: set}})
}

// transfer moves the Email from the folder it was in to the folder (the report's keywords set in
// the same patch); its row follows with its Email id and a uid in the folder.
func (o *jmapOps) transfer(p store.PendingAction, id model.MessageID, to model.Folder) (bool, error) {
	r := o.r
	dest, err := o.ensureFolder(to, 0)
	if err != nil {
		return false, destinationFailed(err)
	}
	jmapID, ok, err := o.message(p, id)
	if err != nil || !ok {
		return err == nil && !o.r.waiting, err
	}
	// The report's keywords (reportKeywords, as over IMAP) go in the same patch as the move.
	u := jmap.EmailUpdate{Keywords: map[string]bool{}, Mailboxes: map[string]bool{}}
	if k, ok := reportKeywords[p.Action.Report]; ok {
		for _, add := range k.add {
			u.Keywords[strings.ToLower(add)] = true
		}
		for _, remove := range k.remove {
			u.Keywords[strings.ToLower(remove)] = false
		}
	}
	if p.SourceFolder != to.ID {
		source, _, known, err := r.s.store.JMAPFolder(r.ctx, p.SourceFolder)
		if err != nil {
			return false, storeErr(err)
		}
		if known && source != dest {
			u.Mailboxes[source] = false
		}
		u.Mailboxes[dest] = true
	}
	if len(u.Keywords)+len(u.Mailboxes) == 0 {
		return true, nil
	}
	if done, err := o.patch(jmapID, u); err != nil || p.SourceFolder == to.ID {
		return done, err
	}
	row, held, err := r.row(id)
	if err != nil || !held {
		return true, err
	}
	if err := r.s.store.SetJMAPMessage(r.ctx, id, to.ID, jmapID, ""); err != nil && !errors.Is(err, store.ErrNoSuchMessage) {
		return false, storeErr(err)
	}
	// Settle only a row still waiting in that folder; a later move has it elsewhere.
	if row.Folder == to.ID && row.UID == 0 {
		uid, err := r.s.store.NextJMAPUID(r.ctx, to.ID)
		if err != nil {
			return false, storeErr(err)
		}
		if err := r.s.settleMove(r.ctx, id, to.ID, uid); err != nil {
			return false, err
		}
	}
	return true, nil
}

// remove deletes the message for good: the Email is destroyed when the folder it was in is its
// only mailbox, else it only leaves that mailbox (its copies elsewhere stay).
func (o *jmapOps) remove(p store.PendingAction, id model.MessageID) (bool, error) {
	jmapID, ok, err := o.message(p, id)
	if err != nil || !ok {
		return err == nil && !o.r.waiting, err
	}
	source, _, known, err := o.r.s.store.JMAPFolder(o.r.ctx, p.SourceFolder)
	if err != nil {
		return false, storeErr(err)
	}
	got, _, _, err := o.c.Emails(o.r.ctx, []string{jmapID}, jmap.GetOptions{Properties: []string{"id", "mailboxIds"}})
	if err != nil {
		return false, o.err(err)
	}
	if len(got) == 0 {
		return true, nil // gone already
	}
	// Not in the folder it was deleted from (restored elsewhere meanwhile, or a folder the server
	// has no mailbox for): the delete is done with, and the Email is left where it is.
	if !known || !slices.Contains(got[0].MailboxIDs, source) {
		return true, nil
	}
	if len(got[0].MailboxIDs) > 1 {
		return o.patch(jmapID, jmap.EmailUpdate{Mailboxes: map[string]bool{source: false}})
	}
	res, err := o.c.SetEmails(o.r.ctx, nil, []string{jmapID})
	if err != nil {
		return false, o.err(err)
	}
	return setDone(jmapID, res.NotDestroyed)
}

// submitter sends by the account's SMTP submission, as over IMAP.
func (o *jmapOps) submitter(out outbound) (func(Submission) (model.SendRefusal, error), error) {
	return smtpSubmitter(o.r, out)
}

// file uploads raw and imports it into the folder's mailbox with the keywords: the Email's id and
// blob.
func (o *jmapOps) file(raw []byte, box string, keywords []string, received model.MessageRow) (string, string, error) {
	blob, err := o.c.Upload(o.r.ctx, raw, "message/rfc822")
	if err != nil {
		return "", "", o.err(err)
	}
	id, err := o.c.Import(o.r.ctx, blob, []string{box}, keywords, received.Date)
	if err != nil {
		return "", "", unrepeatable(o.err(err))
	}
	return id, blob, nil
}

// unrepeatable is err, a failure of a call not safe to send again as it was (an import, which a
// gateway may answer 503 after its server took it), marked so: the next try looks for what it made.
func unrepeatable(err error) error {
	var se *SyncError
	if !errors.As(err, &se) {
		return err
	}
	marked := *se
	marked.Unrepeatable = true
	return &marked
}

// appendDraft imports the draft into Drafts, then destroys the copy saved before (the row's), and
// only then keeps the new copy as the row's: safe to take twice. A copy an earlier try imported
// whose answer was lost (one in Drafts with the draft's Message-ID and its very content) is the
// one kept; a destroy that failed leaves the row on the copy before, so the next try destroys it.
func (o *jmapOps) appendDraft(row model.MessageRow, drafts model.Folder, raw, kept []byte) error {
	r := o.r
	box, err := o.ensureFolder(drafts, 0)
	if err != nil {
		return err
	}
	older, _, hadOne, err := r.s.store.JMAPIDOf(r.ctx, row.ID)
	if err != nil {
		return storeErr(err)
	}
	saved, blob, found, err := o.importedBefore(kept, box, older)
	if err != nil {
		return err
	}
	if !found {
		if saved, blob, err = o.file(kept, box, []string{"$draft", "$seen"}, row); err != nil {
			return err
		}
	}
	if hadOne && older != saved {
		res, err := o.c.SetEmails(r.ctx, nil, []string{older})
		if err != nil {
			return o.err(err)
		}
		if _, err := setDone(older, res.NotDestroyed); err != nil {
			return err
		}
	}
	if err := r.s.store.SetJMAPMessage(r.ctx, row.ID, drafts.ID, saved, blob); err != nil && !errors.Is(err, store.ErrNoSuchMessage) {
		return storeErr(err)
	}
	if row.Folder == drafts.ID && row.UID == 0 {
		uid, err := r.s.store.NextJMAPUID(r.ctx, drafts.ID)
		if err != nil {
			return storeErr(err)
		}
		if err := r.s.store.SetUID(r.ctx, row.ID, uid); err != nil {
			return storeErr(err)
		}
	}
	return r.markKeptProtected(row.ID, raw, kept)
}

// importedBefore is the Email in the mailbox, other than except (the copy saved before), with
// raw's Message-ID and raw as its content: a copy an earlier try imported whose answer was lost.
// False when raw has no Message-ID or none is there.
func (o *jmapOps) importedBefore(raw []byte, box, except string) (string, string, bool, error) {
	parsed, err := mime.ParseHeaders(raw, mime.DefaultLimits())
	mid := bareMessageID(parsed.MessageID)
	if err != nil || mid == "" {
		return "", "", false, nil
	}
	found, _, err := o.c.QueryEmails(o.r.ctx, jmap.Query{InMailboxes: []string{box}, HeaderName: "Message-ID",
		HeaderValue: "<" + mid + ">", Limit: 10}, jmap.GetOptions{Properties: []string{"id", "blobId", "size", "headers"}})
	if err != nil {
		return "", "", false, o.err(err)
	}
	for _, e := range found {
		// The server's match is by containment: the Message-ID is compared whole.
		if e.ID == except || bareMessageID(headerValue(e.Headers, "Message-ID")) != mid || e.Size != len(raw) {
			continue
		}
		// Another app may have saved its own version under the same Message-ID: only this very
		// content is the copy a lost answer left.
		data, err := o.c.Download(o.r.ctx, e.BlobID, len(raw))
		if errors.Is(err, jmap.ErrNotFound) || errors.Is(err, jmap.ErrTooLarge) {
			continue
		}
		if err != nil {
			return "", "", false, o.err(err)
		}
		if bytes.Equal(data, raw) {
			return e.ID, e.BlobID, true, nil
		}
	}
	return "", "", false, nil
}

// fileSent imports the owner's copy into Sent, unless the row's Email is there already (an earlier
// try whose answer was lost), then destroys the draft it was sent from.
func (o *jmapOps) fileSent(p store.PendingAction, row model.MessageRow, raw []byte, sent model.Folder) (bool, error) {
	r, id := o.r, row.ID
	box, err := o.ensureFolder(sent, 0)
	if err != nil {
		return false, err
	}
	draft := p.SourceGraph
	filed := false
	if prev, _, ok, err := r.s.store.JMAPIDOf(r.ctx, id); err != nil {
		return false, storeErr(err)
	} else if ok {
		got, _, _, err := o.c.Emails(r.ctx, []string{prev}, jmap.GetOptions{Properties: []string{"id", "mailboxIds"}})
		if err != nil {
			return false, o.err(err)
		}
		switch {
		case len(got) == 1 && slices.Contains(got[0].MailboxIDs, box):
			filed = true
		case len(got) == 1:
			draft = prev
		}
	}
	if !filed {
		// A copy an earlier try filed, whose answer was lost, is the one kept.
		earlier, found, err := o.filedBefore(raw, box)
		if err != nil {
			return false, err
		}
		if found {
			if err := r.s.store.SetJMAPMessage(r.ctx, id, sent.ID, earlier, ""); err != nil && !errors.Is(err, store.ErrNoSuchMessage) {
				return false, storeErr(err)
			}
			filed = true
		}
	}
	if !filed {
		made, blob, err := o.file(raw, box, []string{"$seen"}, row)
		if err != nil {
			return false, err
		}
		if err := r.s.store.SetJMAPMessage(r.ctx, id, sent.ID, made, blob); err != nil && !errors.Is(err, store.ErrNoSuchMessage) {
			return false, storeErr(err)
		}
	}
	if draft != "" {
		res, err := o.c.SetEmails(r.ctx, nil, []string{draft})
		if err != nil {
			return false, o.err(err)
		}
		if _, err := setDone(draft, res.NotDestroyed); err != nil {
			return false, err
		}
	}
	// A move queued since settles the row itself, with the uid the copy ends with.
	movedSince := slices.ContainsFunc(r.queue, func(later store.PendingAction) bool {
		k := later.Action.Kind
		return later.ID > p.ID && later.Action.Target() == id &&
			(k == model.ActionMove || k == model.ActionMoveTo || k == model.ActionDelete)
	})
	if row.Folder == sent.ID && row.UID == 0 && !movedSince {
		uid, err := r.s.store.NextJMAPUID(r.ctx, sent.ID)
		if err != nil {
			return false, storeErr(err)
		}
		if err := r.s.settleMove(r.ctx, id, sent.ID, uid); err != nil {
			return false, err
		}
	}
	return true, nil
}

// filedBefore is the Email in the mailbox with raw's Message-ID: a copy an earlier try filed whose
// answer was lost. False when raw has none, or none is there.
func (o *jmapOps) filedBefore(raw []byte, box string) (string, bool, error) {
	parsed, err := mime.ParseHeaders(raw, mime.DefaultLimits())
	if err != nil {
		return "", false, nil
	}
	return o.withMessageID(bareMessageID(parsed.MessageID), box)
}

// withMessageID is the Email in the mailbox with the (bare) Message-ID mid; false when mid is ""
// or none is there.
func (o *jmapOps) withMessageID(mid, box string) (string, bool, error) {
	if mid == "" {
		return "", false, nil
	}
	found, _, err := o.c.QueryEmails(o.r.ctx, jmap.Query{InMailboxes: []string{box}, HeaderName: "Message-ID",
		HeaderValue: "<" + mid + ">", Limit: 10}, jmap.GetOptions{Properties: []string{"id", "headers"}})
	if err != nil {
		return "", false, o.err(err)
	}
	for _, e := range found {
		// The server's match is by containment: the Message-ID is compared whole.
		if bareMessageID(headerValue(e.Headers, "Message-ID")) == mid {
			return e.ID, true, nil
		}
	}
	return "", false, nil
}

// listing is the server's mailboxes with their paths, read once until a folder changes.
func (o *jmapOps) listing() ([]jmapListed, error) {
	if o.listed == nil {
		boxes, _, err := o.c.Mailboxes(o.r.ctx)
		if err != nil {
			return nil, o.err(err)
		}
		o.listed = jmapFolders(boxes, o.s.reserved)
	}
	return o.listed, nil
}

// onServer is the Mailbox id the server has at path; false when it has none.
func (o *jmapOps) onServer(path string) (string, bool, error) {
	listed, err := o.listing()
	if err != nil {
		return "", false, err
	}
	for _, f := range listed {
		if f.path == path {
			return f.ID, true, nil
		}
	}
	return "", false, nil
}

// folderAt is the runner's folder at path.
func (o *jmapOps) folderAt(path string) (model.Folder, bool) {
	for _, f := range o.r.folders {
		if f.Path == path {
			return f, true
		}
	}
	return model.Folder{}, false
}

// ensureFolder is the folder's Mailbox id, the mailbox made (its parents first) when it has none:
// unless the server has one at its path already, made by an earlier try whose answer was lost.
func (o *jmapOps) ensureFolder(f model.Folder, depth int) (string, error) {
	r := o.r
	if id, _, ok, err := r.s.store.JMAPFolder(r.ctx, f.ID); err != nil || ok {
		return id, storeErr(err)
	}
	if depth > maxJMAPFolderDepth {
		return "", errFolderWaits
	}
	if id, ok, err := o.onServer(f.Path); err != nil {
		return "", err
	} else if ok {
		return id, storeErr(r.s.store.SetJMAPFolder(r.ctx, f.ID, id))
	}
	parentPath, _ := splitPath(f.Path)
	parent := ""
	if parentPath != "" {
		held, ok := o.folderAt(parentPath)
		if !ok {
			return "", errFolderWaits
		}
		var err error
		if parent, err = o.ensureFolder(held, depth+1); err != nil {
			return "", err
		}
	}
	res, err := o.c.SetMailboxes(r.ctx, map[string]jmap.MailboxProps{"f": {Name: graphName(f), ParentID: parent}}, nil, nil)
	o.listed = nil
	if err != nil {
		return "", o.err(err)
	}
	made, ok := res.Created["f"]
	if !ok {
		// Made meanwhile, by another client or a try whose answer was lost.
		id, found, lerr := o.onServer(f.Path)
		if lerr != nil {
			return "", lerr
		}
		if !found {
			return "", &SyncError{Kind: KindJMAP, Err: &jmap.MethodError{Type: res.NotCreated["f"]}}
		}
		made = id
	}
	return made, storeErr(r.s.store.SetJMAPFolder(r.ctx, f.ID, made))
}

func (o *jmapOps) createFolder(f model.Folder) error {
	_, err := o.ensureFolder(f, 0)
	return err
}

// renameFolder renames the mailbox at from, and moves it under its new parent; the mailboxes under
// it follow by themselves. One the server never had is made at its new path by its own create.
func (o *jmapOps) renameFolder(from, to string) error {
	r := o.r
	held, ok := o.folderAt(from)
	if !ok {
		r.repath(from, to)
		return nil
	}
	id, _, known, err := r.s.store.JMAPFolder(r.ctx, held.ID)
	if err != nil {
		return storeErr(err)
	}
	if !known {
		r.repath(from, to)
		return nil
	}
	toParent, toName := splitPath(to)
	props := jmap.MailboxProps{Name: graphName(model.Folder{Path: toName})}
	if toParent != "" {
		dest, ok := o.folderAt(toParent)
		if !ok {
			return errFolderWaits
		}
		parent, err := o.ensureFolder(dest, 0)
		if err != nil {
			return err
		}
		props.ParentID = parent
	}
	res, err := o.c.SetMailboxes(r.ctx, nil, map[string]jmap.MailboxProps{id: props}, nil)
	o.listed = nil
	if err != nil {
		return o.err(err)
	}
	if _, err := setDone(id, res.NotUpdated); err != nil {
		return err
	}
	r.repath(from, to)
	return nil
}

// deleteFolder destroys the top folder's mailbox and every one under it on the server, deepest
// first (a mailbox with children is not destroyed); the Emails in them alone go with them. One the
// server has not (destroyed already, its answer lost) is done with.
func (o *jmapOps) deleteFolder(paths []model.FolderPath) ([]string, error) {
	r := o.r
	top, ok, err := o.onServer(paths[0].Path)
	if err != nil {
		return nil, err
	}
	deleted := make([]string, 0, len(paths))
	for _, p := range paths {
		deleted = append(deleted, p.Path)
	}
	if !ok {
		return deleted, nil
	}
	listed, err := o.listing()
	if err != nil {
		return nil, err
	}
	children := map[string][]string{}
	for _, f := range listed {
		children[f.ParentID] = append(children[f.ParentID], f.ID)
	}
	var order []string
	var walk func(id string, depth int)
	walk = func(id string, depth int) {
		if depth > maxJMAPFolderDepth || len(order) > maxFolders {
			return
		}
		for _, c := range children[id] {
			walk(c, depth+1)
		}
		order = append(order, id)
	}
	walk(top, 0)
	o.listed = nil
	for _, id := range order {
		res, err := o.c.SetMailboxes(r.ctx, nil, nil, []string{id})
		if err != nil {
			return nil, o.err(err)
		}
		if _, err := setDone(id, res.NotDestroyed); err != nil {
			return nil, err
		}
	}
	return deleted, nil
}
