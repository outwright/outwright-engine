// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"context"
	"errors"
	"time"

	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/mail/writing"
	"github.com/outwright/outwright-engine/store"
)

// The errors of keeping a draft.
var (
	// ErrNoDraftsFolder: the account has no Drafts folder to keep a draft in.
	ErrNoDraftsFolder = errors.New("mail: the account has no Drafts folder")
	// ErrNotADraft: a message written again is not in its account's Drafts.
	ErrNotADraft = errors.New("mail: the message is not a draft")
	// ErrSendPending: a draft written again is queued to be sent as the owner confirmed it.
	ErrSendPending = errors.New("mail: the draft is queued to be sent")
)

// Compose writes the message the request asks for on this store: an original whose body is not
// held is fetched first. limit caps the attachments' bytes, 0 writing's own.
func (c *Coordinator) Compose(ctx context.Context, r writing.Request, limit int) (writing.Draft, error) {
	fallback, err := c.cfg.Store.DefaultAccount(ctx)
	if err != nil {
		return writing.Draft{}, storeErr(err)
	}
	d, err := writing.Compose(ctx, writing.Deps{
		Store: c.cfg.Store, FetchBody: c.FetchBody, Now: c.cfg.Now, AttachmentLimit: limit,
		Requirement: c.cfg.Protections.Requirement, Defaults: c.cfg.Protections.Defaults, DefaultAccount: fallback,
		Open: c.openForWriting, Opened: func(ctx context.Context, id model.MessageID) { c.MarkOpened(ctx, []model.MessageID{id}) },
		PicturesAllowed: c.picturesAllowedFor,
		Answered: func(ctx context.Context, account model.AccountID, header string) (model.MessageRow, bool) {
			m, ok, err := c.cfg.Store.MessageWithHeader(ctx, account, header)
			return m, ok && err == nil
		},
	}, r)
	return d, accountErr(err)
}

// unixOrZero is t in Unix seconds (t is whole seconds), 0 for the zero time.
func unixOrZero(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.Unix()
}

// accountErr is a store's error with an account no longer there as ErrNoSuchAccount, and its
// other errors as SyncErrors; writing's own errors stand.
func accountErr(err error) error {
	switch {
	case errors.Is(err, store.ErrNoSuchAccount):
		return ErrNoSuchAccount
	case errors.Is(err, store.ErrNoSuchMessage):
		return storeErr(err)
	}
	return err
}

// KeepDraft keeps a message written in its account's Drafts, with its body and what it is asked
// to be sent with, queues its send (send) or its save, and answers its id: all in one step, so no
// draft is kept without its change. A draft written again keeps its row and the uid the server
// gave it (ComposeModel.saveRow), and no address counts as having it; one written again from
// another account moves there, the old one deleted through the queue. A draft queued to be sent
// is not written again (ErrSendPending): what goes is what the owner confirmed.
func (c *Coordinator) KeepDraft(ctx context.Context, d writing.Draft, send bool) (model.MessageID, error) {
	id, _, err := c.KeepDraftHeld(ctx, d, send, 0)
	return id, err
}

// KeepDraftHeld is KeepDraft whose send waits hold (at most model.MaxHold) before it goes, so the
// owner may take it back meanwhile (Undo send: DiscardSend), and that also answers the id of the
// change queued (0 when none was).
func (c *Coordinator) KeepDraftHeld(ctx context.Context, d writing.Draft, send bool, hold time.Duration) (model.MessageID, int64, error) {
	ctx = ownersOwn(ctx)
	st := c.cfg.Store
	account, err := st.Account(ctx, d.Account)
	if err != nil {
		if errors.Is(err, store.ErrNoSuchAccount) {
			return 0, 0, ErrNoSuchAccount
		}
		return 0, 0, storeErr(err)
	}
	drafts, err := c.draftsOf(ctx, d.Account)
	if err != nil {
		return 0, 0, err
	}
	from := d.From
	if from.Email == "" {
		from = model.Address{Name: account.DisplayName, Email: account.Email}
	}
	row := model.MessageRow{
		Account: d.Account, Folder: drafts, Thread: d.Thread,
		From: from, To: d.To, Cc: d.Cc,
		Subject: d.Subject, Preview: d.Preview, Date: d.Date, IsRead: true, HasAttachment: d.HasAttachment,
		InboxClass: model.InboxFocused, MessageIDHeader: d.MessageID,
	}
	var leaving model.MessageRow
	if d.Replaces != 0 {
		old, err := st.Message(ctx, d.Replaces)
		switch {
		case errors.Is(err, store.ErrNoSuchMessage):
			// Gone meanwhile: kept as a new draft.
		case err != nil:
			return 0, 0, storeErr(err)
		default:
			oldDrafts, err := c.draftsOf(ctx, old.Account)
			if err != nil || old.Folder != oldDrafts {
				return 0, 0, ErrNotADraft
			}
			if old.Account == d.Account {
				row.ID, row.UID = old.ID, old.UID
			} else {
				leaving = old
			}
		}
	}
	then := model.ActionSaveDraft
	if send {
		then = model.ActionSend
	}
	facts, _ := c.cfg.Protections.bodyFacts(ctx, account, d.Raw)
	// The thread of the message the draft takes the place of, before it goes.
	leavingThreads, err := st.ThreadsLeaving(ctx, []model.MessageID{leaving.ID})
	if err != nil {
		return 0, 0, storeErr(err)
	}
	var until time.Time
	if send && hold > 0 {
		// Rounded up to the second the queue counts in: the send never goes before the owner's
		// Undo, which the app counts from its answer, has ended.
		at := c.cfg.Now().Add(min(hold, model.MaxHold))
		until = at.Truncate(time.Second)
		if until.Before(at) {
			until = until.Add(time.Second)
		}
	}
	id, queued, err := st.KeepDraftQueued(ctx, store.Draft{
		Row: row, Body: d.Raw, Facts: facts, Protection: d.Protection, Then: then, Leaving: leaving.ID,
		HoldUntil: unixOrZero(until),
	})
	switch {
	case errors.Is(err, store.ErrSendPending):
		return 0, 0, ErrSendPending
	case errors.Is(err, store.ErrNoSuchMessage):
		return 0, 0, ErrNotADraft
	case err != nil:
		return 0, 0, storeErr(err)
	}
	if row.ID == 0 {
		c.mailChanged(d.Account, Change{Folder: drafts, Added: []model.MessageID{id}})
	} else {
		c.mailChanged(d.Account, Change{Folder: drafts, Changed: []model.MessageID{id}})
	}
	if leaving.ID != 0 {
		c.Queue().tellEffect(ctx, leaving, leavingThreads)
		c.Changed(leaving.Account)
	}
	if !until.IsZero() {
		c.wakeHeld(d.Account, until)
	}
	c.Changed(d.Account)
	return id, queued, nil
}

// draftsOf is the account's Drafts folder.
func (c *Coordinator) draftsOf(ctx context.Context, account model.AccountID) (model.FolderID, error) {
	drafts, ok, err := c.cfg.Store.FolderOfKind(ctx, account, model.FolderDrafts)
	if err != nil {
		return 0, storeErr(err)
	}
	if !ok {
		return 0, ErrNoDraftsFolder
	}
	return drafts, nil
}

// openForWriting is a message of encrypted shape as the build's protections open it, for a
// reply's quote, a forward or a draft written again; raw as it is when none opens it.
func (c *Coordinator) openForWriting(ctx context.Context, account model.AccountID, raw []byte) model.OpenedMessage {
	a, err := c.cfg.Store.Account(ctx, account)
	if err != nil {
		return model.OpenedMessage{Content: raw}
	}
	return c.cfg.Protections.Open(ctx, a, raw)
}
