// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"cmp"
	"errors"
	"slices"
	"time"

	"github.com/outwright/outwright-engine/adapters/imap"
	"github.com/outwright/outwright-engine/adapters/mime"
	"github.com/outwright/outwright-engine/adapters/smtp"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/accounts"
	"github.com/outwright/outwright-engine/store"
)

// serverOps is each step the queue's runner takes on the account's server, by message, folder and
// bytes: the runner decides what a change asks for and keeps the store's side, the server's side
// is here. A step answering (bool, error) is true when the change is done with (a message already
// gone counts), false with no error when its message was not found this time.
type serverOps interface {
	// setFlag sets (on) or clears the mark a set-read or set-flagged change (kind) is about.
	setFlag(p store.PendingAction, id model.MessageID, kind model.ActionKind, on bool) (bool, error)
	// transfer moves the message to the folder, the row following it there.
	transfer(p store.PendingAction, id model.MessageID, to model.Folder) (bool, error)
	// remove deletes the message for good.
	remove(p store.PendingAction, id model.MessageID) (bool, error)
	// submitter readies the server to take o, once per send: what hands it one submission at a
	// time. A submission's error is the refusal for good it is, or "" when a try may mend it.
	submitter(o outbound) (func(Submission) (model.SendRefusal, error), error)
	// appendDraft keeps kept as the draft's copy in Drafts, every copy saved before removed (the
	// row's, and one a save whose answer was lost left); raw is the draft as written here.
	appendDraft(row model.MessageRow, drafts model.Folder, raw, kept []byte) error
	// fileSent files the owner's copy (raw) of a message sent from p's draft in Sent, once, and
	// takes the draft off the server.
	fileSent(p store.PendingAction, row model.MessageRow, raw []byte, sent model.Folder) (bool, error)
	// createFolder makes the folder on the server, unless it is there already.
	createFolder(f model.Folder) error
	// renameFolder renames the folder at from, and each under it, to to, unless that is done
	// already (its answer lost); the runner's folders follow (runner.repath).
	renameFolder(from, to string) error
	// deleteFolder deletes the folders and every one the server has under them: the paths the
	// server no longer has, also when it fails part way.
	deleteFolder(paths []model.FolderPath) (deleted []string, err error)
}

// pathFollower is a serverOps that keeps folder paths of its own, told of each rename in the run.
type pathFollower interface {
	repath(from, to string)
}

// outbound is a message on its way out: the draft it is sent from, its sender, the message as
// written for sending, and what its protection made of it (Plain: none, it goes as written).
type outbound struct {
	Draft   model.MessageID
	Sender  model.SenderAddress
	Message mime.Outgoing
	Ready   Sealed
	Plain   bool
	// Inline makes the message inline (InlineProtection), for a server that cannot take Ready's
	// MIME; nil when its protection has no inline form, or it is plain.
	Inline func() (mime.Outgoing, error)
	// Pending is the send queued.
	Pending store.PendingAction
}

// imapOps is serverOps on an IMAP connection that is signed in, sending by SMTP. Where a message
// is on the server is worked out for each change from what the changes before it did: a move
// earlier in this run, else the folder and uid the change was queued with, else the uid the row
// was given since, else its Message-ID searched for in that folder.
type imapOps struct {
	r *runner
	c *imap.Client

	moved       map[model.MessageID]moved
	serverPaths map[string]bool
	selected    string
	// status is the selected folder's, as its SELECT said.
	status imap.FolderStatus
	// renumbered are folders the server numbered anew since the store last saw them: no uid held
	// for them means anything now.
	renumbered map[model.FolderID]bool
	// borrow, when set, lends the connection a change runs on (the queue borrows per change, c
	// is then the lease's); nil runs every change on c.
	borrow func() (*Lease, error)
	lease  *Lease
}

// take borrows the connection the next change runs on, unless one is held: what it has selected
// is selected again, so a SELECT's answer is the change's own.
func (o *imapOps) take() (fresh bool, err error) {
	if o.borrow == nil || o.lease != nil {
		return false, nil
	}
	l, err := o.borrow()
	if err != nil {
		return false, err
	}
	o.lease, o.c, o.selected = l, l.Client(), ""
	return l.fresh, nil
}

// give gives the connection back (kept unless err broke it), for the work that waits.
func (o *imapOps) give(err error) {
	if o.lease == nil {
		return
	}
	o.lease.Selected("")
	o.lease.Return(err)
	o.lease, o.c, o.selected = nil, nil, ""
}

func newIMAPOps(r *runner, c *imap.Client) *imapOps {
	return &imapOps{r: r, c: c, moved: map[model.MessageID]moved{}, renumbered: map[model.FolderID]bool{}}
}

// locState is what is known of where a message is on the server.
type locState int

const (
	// found: in folder, numbered uid.
	found locState = iota
	// unknown: it can't be told yet; ask again next time.
	unknown
	// gone: there is nothing on the server to act on.
	gone
)

type location struct {
	state  locState
	folder model.Folder
	uid    uint32
}

// moved is where a message went in this run; uid 0 when the server did not say.
type moved struct {
	folder model.Folder
	uid    uint32
	header string
}

func (o *imapOps) setFlag(p store.PendingAction, id model.MessageID, kind model.ActionKind, on bool) (bool, error) {
	flag := `\Seen`
	if kind == model.ActionSetFlagged {
		flag = `\Flagged`
	}
	loc, err := o.locate(id, p)
	if err != nil || loc.state != found {
		return loc.state == gone, err
	}
	if err := o.selectFolder(loc.folder); err != nil {
		return false, err
	}
	return true, imapErr(o.c.SetFlags(o.r.ctx, []string{flag}, []uint32{loc.uid}, on))
}

// reportKeywords are the keywords each report adds and takes away (IANA's IMAP and JMAP
// Keywords: $Junk and $NotJunk exclude each other, $Phishing goes with $Junk).
var reportKeywords = map[model.Report]struct{ add, remove []string }{
	model.ReportJunk:     {[]string{"$Junk"}, []string{"$NotJunk"}},
	model.ReportPhishing: {[]string{"$Junk", "$Phishing"}, []string{"$NotJunk"}},
	model.ReportNotJunk:  {[]string{"$NotJunk"}, []string{"$Junk", "$Phishing"}},
}

// report sets the report's keywords on the message where it is, before it moves, so they go
// along. Only keywords the folder keeps are set; a server that refuses them still gets the move.
func (o *imapOps) report(loc location, r model.Report) error {
	if err := o.selectFolder(loc.folder); err != nil {
		return err
	}
	k := reportKeywords[r]
	for _, change := range []struct {
		flags []string
		add   bool
	}{{k.add, true}, {k.remove, false}} {
		var kept []string
		for _, f := range change.flags {
			if o.status.Keeps(f) {
				kept = append(kept, f)
			}
		}
		if len(kept) == 0 {
			continue
		}
		err := o.c.SetFlags(o.r.ctx, kept, []uint32{loc.uid}, change.add)
		if errors.Is(err, imap.ErrNo) || errors.Is(err, imap.ErrBad) {
			continue
		}
		if err != nil {
			return imapErr(err)
		}
	}
	return nil
}

func (o *imapOps) transfer(p store.PendingAction, id model.MessageID, to model.Folder) (bool, error) {
	r := o.r
	header, err := o.header(id)
	if err != nil {
		return false, err
	}
	loc, err := o.locate(id, p)
	if err != nil || loc.state != found {
		return loc.state == gone, err
	}
	if p.Action.Report != "" {
		if err := o.report(loc, p.Action.Report); err != nil {
			return false, err
		}
	}
	if loc.folder.ID == to.ID {
		return true, nil
	}
	if err := o.ensureOnServer(to); err != nil {
		return false, destinationFailed(err)
	}
	if err := o.selectFolder(loc.folder); err != nil {
		return false, err
	}
	flags, err := o.c.Flags(r.ctx, []uint32{loc.uid})
	if err != nil {
		return false, imapErr(err)
	}
	var newUID uint32
	if current, ok := flags[loc.uid]; ok && !slices.Contains(current, `\Deleted`) {
		if newUID, err = o.moveOrCopy(loc.uid, loc.folder, to, header); err != nil {
			return false, err
		}
	} else if ok {
		// Copied and marked before a drop: only the clean-up is left.
		if err := o.removeFromServer([]uint32{loc.uid}); err != nil {
			return false, err
		}
	}
	// Gone from the source altogether (moved by another client, or by MOVE before a drop): done.
	// A server that did not say the new uid (no UIDPLUS) is asked by Message-ID, so the row keeps
	// its number and a change queued behind the move, run later, still finds the message.
	if newUID == 0 && header != "" {
		loc, err := o.search(header, to)
		if err != nil {
			return false, err
		}
		if loc.state == found {
			newUID = loc.uid
		}
	}
	o.moved[id] = moved{folder: to, uid: newUID, header: header}
	// Settle only a row still waiting in that folder, and only by the last move queued: a later one
	// has it elsewhere, or brings it back here with another uid.
	if row, ok, err := r.row(id); err != nil {
		return false, err
	} else if ok && row.Folder == to.ID && row.UID == 0 && !r.movedLater(p, id) {
		if err := r.s.settleMove(r.ctx, id, to.ID, newUID); err != nil {
			return false, err
		}
	}
	return true, nil
}

// moveOrCopy is MOVE, or COPY and delete. Without MOVE a drop can come between the copy and the
// delete, so a copy already in the destination (by Message-ID) is not made again.
func (o *imapOps) moveOrCopy(uid uint32, from, to model.Folder, header string) (uint32, error) {
	if !o.c.Capabilities()["MOVE"] && header != "" {
		loc, err := o.search(header, to)
		if err != nil {
			return 0, err
		}
		if loc.state == found {
			if err := o.selectFolder(from); err != nil {
				return 0, err
			}
			return loc.uid, o.removeFromServer([]uint32{uid})
		}
	}
	if err := o.selectFolder(from); err != nil {
		return 0, err
	}
	uids, err := o.c.Move(o.r.ctx, []uint32{uid}, to.Path)
	return uids[uid], imapErr(err)
}

// remove marks the message \Deleted and expunges it (only that uid, so only with UIDPLUS; without
// it the mark stays).
func (o *imapOps) remove(p store.PendingAction, id model.MessageID) (bool, error) {
	loc, err := o.locate(id, p)
	if err != nil || loc.state != found {
		return loc.state == gone, err
	}
	if err := o.selectFolder(loc.folder); err != nil {
		return false, err
	}
	return true, o.removeFromServer([]uint32{loc.uid})
}

// locate is where the message is on the server as of this change.
func (o *imapOps) locate(id model.MessageID, p store.PendingAction) (location, error) {
	r := o.r
	if earlier, ok := o.moved[id]; ok {
		if earlier.uid > 0 {
			return location{state: found, folder: earlier.folder, uid: earlier.uid}, nil
		}
		return o.search(earlier.header, earlier.folder)
	}
	folder, ok := r.folderByID(p.SourceFolder)
	if !ok {
		return location{state: gone}, nil
	}
	if err := o.selectFolder(folder); err != nil {
		return location{}, err
	}
	row, held, err := r.row(id)
	if err != nil {
		return location{}, err
	}
	if !held {
		// Its row went here (a delete for good): the Message-ID it was queued with finds it.
		row.MessageIDHeader = p.SourceMessageID
	}
	if o.renumbered[folder.ID] {
		// The queued uid, and the row's, may now name another message: only the Message-ID tells,
		// and without a match the change waits, no longer tied to the number.
		if p.SourceUID > 0 {
			if err := r.s.store.ForgetSourceUID(r.ctx, p.ID); err != nil {
				return location{}, storeErr(err)
			}
		}
		if row.MessageIDHeader == "" {
			return location{state: unknown}, nil
		}
		loc, err := o.search(row.MessageIDHeader, folder)
		if err == nil && loc.state == gone {
			loc.state = unknown
		}
		return loc, err
	}
	if p.SourceUID > 0 {
		return location{state: found, folder: folder, uid: p.SourceUID}, nil
	}
	if held && row.Folder == folder.ID && row.UID > 0 {
		return location{state: found, folder: folder, uid: row.UID}, nil
	}
	// Queued before the server ever numbered it (a draft never saved there): what its Message-ID
	// doesn't find in that folder, the server never had.
	loc, err := o.search(row.MessageIDHeader, folder)
	if err == nil && loc.state == unknown {
		loc.state = gone
	}
	return loc, err
}

// search finds the message with this Message-ID in folder: unknown when none is there, gone when
// there is no Message-ID to look for.
func (o *imapOps) search(header string, folder model.Folder) (location, error) {
	if header == "" {
		return location{state: gone}, nil
	}
	if err := o.selectFolder(folder); err != nil {
		return location{}, err
	}
	uids, err := o.c.UIDsWithMessageID(o.r.ctx, header)
	if err != nil {
		return location{}, imapErr(err)
	}
	if len(uids) == 0 {
		return location{state: unknown}, nil
	}
	return location{state: found, folder: folder, uid: slices.Max(uids)}, nil
}

func (o *imapOps) header(id model.MessageID) (string, error) {
	row, ok, err := o.r.row(id)
	if err != nil {
		return "", err
	}
	if ok && row.MessageIDHeader != "" {
		return row.MessageIDHeader, nil
	}
	return o.moved[id].header, nil
}

func (o *imapOps) removeFromServer(uids []uint32) error {
	if err := o.c.SetFlags(o.r.ctx, []string{`\Deleted`}, uids, true); err != nil {
		return imapErr(err)
	}
	if err := o.c.Expunge(o.r.ctx, uids); err != nil && !errors.Is(err, imap.ErrExtensionMissing) {
		return imapErr(err)
	}
	return nil
}

func (o *imapOps) selectFolder(f model.Folder) error {
	if o.selected == f.Path {
		return nil
	}
	o.selected = ""
	status, err := o.c.Select(o.r.ctx, f.Path)
	if err != nil {
		return imapErr(err)
	}
	o.selected, o.status = f.Path, status
	if f.UIDValidity != 0 && status.UIDValidity != f.UIDValidity {
		o.renumbered[f.ID] = true
	}
	return nil
}

// isOnServer is whether a folder made here (for a kind the account lacked) is on the server yet.
func (o *imapOps) isOnServer(f model.Folder) (bool, error) {
	if f.UIDValidity != 0 {
		return true, nil
	}
	if o.serverPaths == nil {
		listed, err := o.c.ListFolders(o.r.ctx)
		if err != nil {
			return false, imapErr(err)
		}
		o.serverPaths = map[string]bool{}
		for _, l := range listed {
			o.serverPaths[l.Path] = true
		}
	}
	return o.serverPaths[f.Path], nil
}

// ensureOnServer makes a folder the server has not got yet before anything goes to it. The path
// of a folder made here is ours and plain ASCII, so it is its own name. One made meanwhile by
// another client is no failure; any other refusal leaves the change queued.
func (o *imapOps) ensureOnServer(f model.Folder) error {
	if ok, err := o.isOnServer(f); err != nil || ok {
		return err
	}
	// The path is already the server's (modified UTF-7): made as it is, never encoded again.
	if err := o.c.CreatePath(o.r.ctx, f.Path); err != nil {
		return imapErr(err)
	}
	o.serverPaths[f.Path] = true
	return nil
}

// submitter sends each submission by SMTP, signing in again once when the server refuses the
// sign-in.
func (o *imapOps) submitter(out outbound) (func(Submission) (model.SendRefusal, error), error) {
	return smtpSubmitter(o.r, out)
}

// smtpSubmitter hands each submission of out to the account's SMTP server (RFC 6409), signed in
// with its credential: what sends mail for an account whose mail comes over IMAP or JMAP.
func smtpSubmitter(r *runner, out outbound) (func(Submission) (model.SendRefusal, error), error) {
	at, ok := accounts.Endpoint(r.account.SMTP)
	if !ok {
		return nil, smtpErr(&smtp.Error{Kind: smtp.KindNet, Net: accounts.ErrUnknownSecurity})
	}
	cred, err := r.s.accounts.Credentials(r.ctx, r.account)
	if err != nil {
		return nil, credentialErr(err)
	}
	pause := smtpPause(at, r.account.User)
	return func(sub Submission) (model.SendRefusal, error) {
		if r.s.sendHold.on() || r.smtpPaused(pause) {
			// The sending is held for the owner, or the server asked to come back later: the send
			// waits.
			return "", errSendWaits
		}
		err := signInRenewing(r.ctx, r.s.accounts, r.account, cred, func(cred accounts.Credential) error {
			return smtp.Send(r.ctx, at, r.s.accounts.TLS, r.account.User, cred.SMTP(), out.Sender.Email, sub.Recipients, sub.Wire)
		}, smtpRefused)
		r.noteSMTPAnswer(pause, err)
		if err == nil || errors.Is(err, ErrNeedsSignIn) || errors.Is(err, ErrCancelled) {
			return "", err
		}
		// The reply to its data lost, the message may have gone: never sent again unasked.
		if se := (*smtp.Error)(nil); errors.As(err, &se) && se.MayHaveBeenTaken() {
			return model.MaybeSent, &SyncError{Kind: KindSMTP, Detail: DetailMaybeSent, Err: err}
		}
		refusal, final := sendRefusal(err)
		if !final {
			return "", smtpErr(err)
		}
		return refusal, smtpErr(err)
	}, nil
}

func (o *imapOps) appendDraft(row model.MessageRow, drafts model.Folder, raw, kept []byte) error {
	r := o.r
	if err := o.ensureOnServer(drafts); err != nil {
		return err
	}
	// Selected first, so a folder the server has numbered anew is known before the row's uid is
	// trusted.
	if err := o.selectFolder(drafts); err != nil {
		return err
	}
	older := map[uint32]bool{}
	if row.MessageIDHeader != "" {
		uids, err := o.c.UIDsWithMessageID(r.ctx, row.MessageIDHeader)
		if err != nil {
			return imapErr(err)
		}
		for _, uid := range uids {
			older[uid] = true
		}
	}
	if row.Folder == drafts.ID && row.UID > 0 && !o.renumbered[drafts.ID] {
		older[row.UID] = true
	}
	newUID, _, err := o.c.Append(r.ctx, kept, drafts.Path, []string{`\Draft`, `\Seen`})
	if err != nil {
		return imapErr(err)
	}
	delete(older, newUID)
	if len(older) > 0 {
		uids := make([]uint32, 0, len(older))
		for uid := range older {
			uids = append(uids, uid)
		}
		slices.Sort(uids)
		if err := o.removeFromServer(uids); err != nil {
			return err
		}
	}
	if err := r.markKeptProtected(row.ID, raw, kept); err != nil {
		return err
	}
	// Without APPENDUID the next sync finds the new copy by its Message-ID.
	return storeErr(r.s.store.SetUID(r.ctx, row.ID, newUID))
}

// gmailSentWait is how long apart Sent is looked in for the copy Gmail files itself, and
// gmailSentTries how many times, before one is appended after all.
var (
	gmailSentWait  = time.Second
	gmailSentTries = 5
)

// awaitFiled looks for the sent mail in Sent until Gmail has filed it there (within a second, as
// seen), a few times at most.
func (o *imapOps) awaitFiled(header string, sent model.Folder) (location, error) {
	loc := location{state: unknown}
	after := time.After
	if o.r.s.sentWait != nil {
		after = o.r.s.sentWait
	}
	for range gmailSentTries {
		select {
		case <-o.r.ctx.Done():
			return location{}, o.r.ctx.Err()
		case <-after(gmailSentWait):
		}
		seen, err := o.search(header, sent)
		if err != nil || seen.state == found {
			return seen, err
		}
		loc = seen
	}
	return loc, nil
}

// fileSent appends the copy to Sent unless one is there already (by Message-ID: an earlier try
// whose answer was lost, or a server that files its own), then removes the draft it was sent from
// from the server's Drafts.
func (o *imapOps) fileSent(p store.PendingAction, row model.MessageRow, raw []byte, sent model.Folder) (bool, error) {
	r, id := o.r, row.ID
	if err := o.ensureOnServer(sent); err != nil {
		return false, err
	}
	header := row.MessageIDHeader
	loc, err := o.search(header, sent)
	if err != nil {
		return false, err
	}
	if loc.state != found && header != "" && o.c.IsGmail() {
		if loc, err = o.awaitFiled(header, sent); err != nil {
			return false, err
		}
	}
	uid := loc.uid
	if loc.state != found {
		appended, _, err := o.c.Append(r.ctx, raw, sent.Path, []string{`\Seen`})
		if err != nil {
			return false, imapErr(err)
		}
		uid = appended
	}
	if drafts, ok := r.folderByID(p.SourceFolder); ok && drafts.ID != sent.ID {
		on, err := o.isOnServer(drafts)
		if err != nil {
			return false, err
		}
		if on {
			loc, err := o.serverDraft(header, drafts, p)
			if err != nil {
				return false, err
			}
			if loc.state == found {
				if err := o.selectFolder(loc.folder); err != nil {
					return false, err
				}
				if err := o.removeFromServer([]uint32{loc.uid}); err != nil {
					return false, err
				}
			}
		}
	}
	o.moved[id] = moved{folder: sent, uid: uid, header: header}
	// A move queued since settles the row itself, with the uid the copy ends with.
	if row.Folder == sent.ID && !r.movedLater(p, id) {
		if err := r.s.settleMove(r.ctx, id, sent.ID, uid); err != nil {
			return false, err
		}
	}
	return true, nil
}

// serverDraft is the server's copy of the draft a message was sent from: by the uid it had when
// it was sent, else by Message-ID.
func (o *imapOps) serverDraft(header string, drafts model.Folder, p store.PendingAction) (location, error) {
	if err := o.selectFolder(drafts); err != nil {
		return location{}, err
	}
	if p.SourceUID > 0 && !o.renumbered[drafts.ID] {
		return location{state: found, folder: drafts, uid: p.SourceUID}, nil
	}
	return o.search(header, drafts)
}

// createFolder makes the folder and subscribes it.
func (o *imapOps) createFolder(f model.Folder) error {
	if err := o.ensureOnServer(f); err != nil {
		return err
	}
	return o.subscription(f.Path, true)
}

// renameFolder renames on the server; the subscriptions follow it, RENAME leaving them behind
// (RFC 3501).
func (o *imapOps) renameFolder(from, to string) error {
	r := o.r
	delimiter := r.delimiter()
	under, err := o.c.ListUnder(r.ctx, from, delimiter)
	if err != nil {
		return imapErr(err)
	}
	if len(under) > 0 {
		if err := o.leaveSelected(); err != nil {
			return err
		}
		if err := o.c.Rename(r.ctx, from, to); err != nil {
			return imapErr(err)
		}
	}
	r.repath(from, to)
	o.serverPaths = nil
	for _, f := range under {
		rest, _ := remainder(f.Path, from, delimiter)
		if err := o.subscription(f.Path, false); err != nil {
			return err
		}
		if err := o.subscription(to+rest, true); err != nil {
			return err
		}
	}
	// Renamed before, its answer lost: nothing was under the old name, and the folder is
	// subscribed all the same.
	return o.subscription(to, true)
}

// repath gives the folders of the messages moved earlier in the run the start to where they
// started from.
func (o *imapOps) repath(from, to string) {
	for id, m := range o.moved {
		if rest, ok := remainder(m.folder.Path, from, m.folder.Delimiter); ok {
			m.folder.Path = to + rest
			o.moved[id] = m
		}
	}
}

// deleteFolder deletes deepest first, each unsubscribed before.
func (o *imapOps) deleteFolder(paths []model.FolderPath) ([]string, error) {
	r := o.r
	listed, err := o.c.ListUnder(r.ctx, paths[0].Path, r.delimiter())
	if err != nil {
		return nil, imapErr(err)
	}
	slices.SortFunc(listed, func(a, b imap.Folder) int { return cmp.Compare(len(b.Path), len(a.Path)) })
	if err := o.leaveSelected(); err != nil {
		return nil, err
	}
	var deleted []string
	for _, held := range paths {
		if !slices.ContainsFunc(listed, func(f imap.Folder) bool { return f.Path == held.Path }) {
			deleted = append(deleted, held.Path)
		}
	}
	for _, f := range listed {
		if err := o.subscription(f.Path, false); err != nil {
			return deleted, err
		}
		if err := o.c.Delete(r.ctx, f.Path); err != nil {
			return deleted, imapErr(err)
		}
		deleted = append(deleted, f.Path)
	}
	o.serverPaths = nil
	return deleted, nil
}

// leaveSelected leaves whatever the connection has selected (an earlier sync's folder too):
// UNSELECT, else the Inbox selected, so a server that won't rename or delete a folder in use isn't
// asked to; the next change selects its own. A refused SELECT is no refusal of the folder change:
// it waits for the next run.
func (o *imapOps) leaveSelected() error {
	o.selected = ""
	left, err := o.c.LeaveSelected(o.r.ctx)
	if err != nil {
		return imapErr(err)
	}
	if left {
		return nil
	}
	status, err := o.c.Select(o.r.ctx, "INBOX")
	if err != nil {
		if se := imapErr(err); breaks(se) {
			return se
		}
		return errFolderWaits
	}
	o.selected, o.status = "INBOX", status
	return nil
}

// subscription subscribes or unsubscribes the folder; a refusal is no failure, a broken
// connection is.
func (o *imapOps) subscription(path string, on bool) error {
	var err error
	if on {
		err = o.c.Subscribe(o.r.ctx, path)
	} else {
		err = o.c.Unsubscribe(o.r.ctx, path)
	}
	if err != nil && breaks(imapErr(err)) {
		return imapErr(err)
	}
	return nil
}
